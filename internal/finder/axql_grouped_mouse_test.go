package finder

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func newGroupedMouseTestPicker(t *testing.T, count int) *picker {
	t.Helper()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	baseDir := t.TempDir()

	harnesses := []string{"claude", "codex", "pi", "opencode"}
	rows := make([]session.Session, 0, count)
	meta := make(map[string]view.RowMeta, count)
	for i := range count {
		id := fmt.Sprintf("s%02d", i+1)
		harness := harnesses[i%len(harnesses)]
		host := ""
		if i%3 == 2 {
			host = "east"
		}
		s := session.Session{
			Details: session.Details{
				ID:      id,
				Name:    fmt.Sprintf("sess-%02d", i+1),
				Title:   fmt.Sprintf("work-%02d", i+1),
				Harness: harness,
				Dir:     filepath.Join(baseDir, id),
				Last:    now.Add(-time.Duration(i) * time.Minute),
			},
			Host: host,
		}
		rows = append(rows, s)
		meta[session.Key(s)] = view.RowMeta{
			Runtime: state.Runtime{State: state.Live, Activity: state.Idle},
			Mux:     "tmux",
		}
	}

	cfg := config.Default()
	cfg.Picker = config.PickerConfig{
		Groups: []config.PickerGroupPreset{
			{
				ID:     "host_harness",
				Label:  "Host + Harness",
				Target: config.PickerTargetSessions,
				By:     config.StringList{"COALESCE(host, 'local')", "harness"},
			},
		},
	}

	p := newPresetTestPicker(t, cfg, rows, meta)
	p.presets.nowFn = func() time.Time { return now }
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostOnline, Sessions: count},
		{Name: "east", State: view.HostOnline, Sessions: count / 3},
		{Name: "west", State: view.HostOffline, Sessions: 0},
	}
	p.sc.cols, p.sc.rows = 120, 32
	p.invalidatePresetSnapshot()
	return p
}

func doubleClickAt(p *picker, x, y int) bool {
	if click(p, x, y) {
		return true
	}
	return click(p, x, y)
}

func TestAXQLGroupedMouseSelectsAndOpensExactSessionRejectingHeadersAndBlanks(t *testing.T) {
	p := newGroupedMouseTestPicker(t, 8)
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{groupID: "host_harness"}, true, true) {
		t.Fatalf("activate grouped sessions_live failed: %q", p.axql.errText)
	}
	p.sc.cols, p.sc.rows = 120, 44
	_ = p.frameLines()

	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil {
		t.Fatal("missing active grouped AXQL result")
	}
	fp := rs.formattedPage()
	if !fp.grouped || len(fp.display) <= len(resp.Rows) {
		t.Fatalf("expected grouped display rows > data rows: grouped=%v display=%d data=%d", fp.grouped, len(fp.display), len(resp.Rows))
	}
	g := p.geometry()
	if g.list.h <= len(fp.display) {
		t.Fatalf("expected blank lines below grouped rows in tall viewport: list.h=%d display=%d", g.list.h, len(fp.display))
	}

	// Find a data row whose display index differs from its data index and that
	// has a distinct immediate neighbor data row (plus multiple headers).
	var headers []int
	targetDisp := -1
	neighborDisp := -1
	for di, item := range fp.display {
		if item.isHeader {
			headers = append(headers, di)
			continue
		}
		if targetDisp < 0 && di > item.dataIdx+1 {
			targetDisp = di
			continue
		}
		if targetDisp >= 0 && neighborDisp < 0 {
			neighborDisp = di
		}
	}
	if len(headers) < 2 || targetDisp < 0 || neighborDisp < 0 {
		t.Fatalf("unexpected grouped layout: headers=%v targetDisp=%d neighborDisp=%d", headers, targetDisp, neighborDisp)
	}

	targetData := fp.display[targetDisp].dataIdx
	neighborData := fp.display[neighborDisp].dataIdx
	targetKey := resp.SessionKeys[targetData]
	neighborKey := resp.SessionKeys[neighborData]
	if targetKey == neighborKey || targetKey == "" || neighborKey == "" {
		t.Fatalf("expected distinct Session keys: target=%q neighbor=%q", targetKey, neighborKey)
	}
	if targetDisp < len(resp.SessionKeys) && resp.SessionKeys[targetDisp] == targetKey {
		t.Fatalf("fixture display index %d unexpectedly shared key with data index %d", targetDisp, targetData)
	}

	clickX := g.list.x + 4

	// 1. Clicking and double-clicking every group header is rejected.
	rs.rowCursor = 0
	for _, hDisp := range headers {
		y := g.list.y + hDisp
		if click(p, clickX, y) || doubleClickAt(p, clickX, y) {
			t.Fatalf("clicking group header at display %d opened a Session: %+v", hDisp, p.choice)
		}
		if rs.rowCursor != 0 || p.gesture.target != "" || p.lastClickKey != "" || len(p.choice.Picked) != 0 {
			t.Fatalf("header click at display %d mutated state: cursor=%d gesture=%q lastClick=%q picked=%+v",
				hDisp, rs.rowCursor, p.gesture.target, p.lastClickKey, p.choice.Picked)
		}
	}

	// 2. Clicking and double-clicking blank lines below the last display row is rejected.
	blankY := g.list.y + len(fp.display)
	if click(p, clickX, blankY) || doubleClickAt(p, clickX, blankY) {
		t.Fatalf("clicking blank line opened a Session: %+v", p.choice)
	}
	if rs.rowCursor != 0 || p.gesture.target != "" || p.lastClickKey != "" {
		t.Fatalf("blank line click mutated state: cursor=%d gesture=%q lastClick=%q", rs.rowCursor, p.gesture.target, p.lastClickKey)
	}

	// 3. Single-click target selects exact data row (NOT display index), updates preview, does not open.
	targetY := g.list.y + targetDisp
	neighborY := g.list.y + neighborDisp
	if click(p, clickX, targetY) || len(p.choice.Picked) != 0 {
		t.Fatalf("single click on grouped row opened Session: %+v", p.choice)
	}
	if rs.rowCursor != targetData {
		t.Fatalf("grouped click selected dataIdx=%d, want %d (displayIdx=%d)", rs.rowCursor, targetData, targetDisp)
	}
	if got := p.currentPreviewSubject().sessionKey; got != targetKey {
		t.Fatalf("preview sessionKey=%q, want %q", got, targetKey)
	}
	// Click key must stay lean and never serialize row cell text or SQL query text.
	if strings.Contains(p.lastClickKey, "SELECT") || strings.Contains(p.lastClickKey, "work-") {
		t.Fatalf("lastClickKey leaked SQL or row cell text: %q", p.lastClickKey)
	}

	// 4. Clicking a header or blank line between two clicks on target breaks double-click.
	if click(p, clickX, g.list.y+headers[1]) {
		t.Fatal("intervening header click opened Session")
	}
	if p.lastClickKey != "" {
		t.Fatalf("header click did not clear lastClickKey: %q", p.lastClickKey)
	}
	if click(p, clickX, targetY) || len(p.choice.Picked) != 0 {
		t.Fatalf("click after header click should not double-click open: %+v", p.choice)
	}
	if click(p, clickX, blankY) {
		t.Fatal("intervening blank click opened Session")
	}
	if p.lastClickKey != "" {
		t.Fatalf("blank line click did not clear lastClickKey: %q", p.lastClickKey)
	}
	if click(p, clickX, targetY) || len(p.choice.Picked) != 0 {
		t.Fatalf("click after blank click should not double-click open: %+v", p.choice)
	}

	// 5. Clicking target then immediate neighbor selects neighbor without opening either.
	if click(p, clickX, neighborY) || len(p.choice.Picked) != 0 {
		t.Fatalf("clicking neighbor after target should select without opening: %+v", p.choice)
	}
	if rs.rowCursor != neighborData || p.currentPreviewSubject().sessionKey != neighborKey {
		t.Fatalf("neighbor click selected cursor=%d preview=%q, want %d/%q",
			rs.rowCursor, p.currentPreviewSubject().sessionKey, neighborData, neighborKey)
	}

	// 6. Double-clicking target opens ONLY exact target Session (never neighbor or display-index row).
	p.lastClickKey = ""
	if !doubleClickAt(p, clickX, targetY) {
		t.Fatalf("double-click on grouped row %q did not open (err=%q)", targetKey, p.axql.errText)
	}
	if len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != targetKey {
		t.Fatalf("double-click opened %+v, want exact Session %q", p.choice.Picked, targetKey)
	}

	// 7. Double-clicking neighbor opens ONLY exact neighbor Session.
	p.choice = Choice{}
	p.lastClickKey = ""
	if !doubleClickAt(p, clickX, neighborY) {
		t.Fatalf("double-click on neighbor %q did not open (err=%q)", neighborKey, p.axql.errText)
	}
	if len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != neighborKey {
		t.Fatalf("double-click opened %+v, want exact neighbor %q", p.choice.Picked, neighborKey)
	}

	if rs.formatRuns != 1 {
		t.Fatalf("grouped mouse interactions re-formatted cached page: formatRuns=%d, want 1", rs.formatRuns)
	}
}

func TestAXQLGroupedMouseScrolledViewportAndHeaderPullIn(t *testing.T) {
	p := newGroupedMouseTestPicker(t, 10)
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{groupID: "host_harness"}, true, true) {
		t.Fatalf("activate grouped sessions_live failed: %q", p.axql.errText)
	}
	// Compact height so the grouped table strictly requires vertical scrolling.
	p.sc.cols, p.sc.rows = 120, 16
	_ = p.frameLines()

	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil {
		t.Fatal("missing active grouped AXQL result")
	}
	fp := rs.formattedPage()
	g := p.geometry()
	if g.list.h >= len(fp.display) || g.list.h < 3 {
		t.Fatalf("unexpected compact list height=%d for display=%d", g.list.h, len(fp.display))
	}

	// Scroll to the bottom so rs.rowTop > 0 and visible display indices exceed len(resp.Rows).
	p.gridMove(len(resp.Rows) - 1)
	_ = p.frameLines()
	if rs.rowTop <= 0 {
		t.Fatalf("expected scrolled grouped viewport rowTop > 0, got %d", rs.rowTop)
	}
	if rs.rowTop+g.list.h-1 < len(resp.Rows) {
		t.Fatalf("expected bottom visible display index >= len(resp.Rows): top=%d h=%d rows=%d", rs.rowTop, g.list.h, len(resp.Rows))
	}

	clickX := g.list.x + 4

	// Find a visible header and two visible data rows near the bottom (including displayIdx >= len(resp.Rows)).
	visHeaderY := -1
	var visData []struct {
		y       int
		dispIdx int
		dataIdx int
		key     string
	}
	for r := 0; r < g.list.h; r++ {
		dispIdx := rs.rowTop + r
		if dispIdx >= len(fp.display) {
			break
		}
		item := fp.display[dispIdx]
		if item.isHeader {
			if visHeaderY < 0 {
				visHeaderY = g.list.y + r
			}
			continue
		}
		visData = append(visData, struct {
			y       int
			dispIdx int
			dataIdx int
			key     string
		}{
			y:       g.list.y + r,
			dispIdx: dispIdx,
			dataIdx: item.dataIdx,
			key:     resp.SessionKeys[item.dataIdx],
		})
	}
	if len(visData) < 2 {
		t.Fatalf("expected at least 2 visible data rows in scrolled viewport, got %d", len(visData))
	}

	// Visible header in scrolled viewport is rejected without changing cursor.
	if visHeaderY >= 0 {
		beforeCursor := rs.rowCursor
		if click(p, clickX, visHeaderY) || doubleClickAt(p, clickX, visHeaderY) {
			t.Fatalf("scrolled group header click opened Session: %+v", p.choice)
		}
		if rs.rowCursor != beforeCursor || p.lastClickKey != "" {
			t.Fatalf("scrolled header click mutated cursor %d->%d or lastClick=%q", beforeCursor, rs.rowCursor, p.lastClickKey)
		}
	}

	// Click & double-click last visible data row (displayIdx >= len(resp.Rows)) vs its neighbor.
	bottom := visData[len(visData)-1]
	prev := visData[len(visData)-2]
	if bottom.dispIdx < len(resp.Rows) {
		t.Fatalf("expected bottom row displayIdx (%d) >= len(resp.Rows) (%d)", bottom.dispIdx, len(resp.Rows))
	}
	if click(p, clickX, prev.y) || rs.rowCursor != prev.dataIdx {
		t.Fatalf("scrolled neighbor click failed: cursor=%d want=%d", rs.rowCursor, prev.dataIdx)
	}
	if click(p, clickX, bottom.y) || rs.rowCursor != bottom.dataIdx || len(p.choice.Picked) != 0 {
		t.Fatalf("scrolled bottom row click failed: cursor=%d want=%d picked=%+v", rs.rowCursor, bottom.dataIdx, p.choice.Picked)
	}
	if !click(p, clickX, bottom.y) || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != bottom.key {
		t.Fatalf("scrolled bottom double-click opened %+v, want exact %q", p.choice.Picked, bottom.key)
	}
	p.choice = Choice{}

	// Clipped coordinates outside g.list (including right below g.list.y+g.list.h)
	// must never map to a data row or move the cursor.
	ag := p.activeGrid().(axqlGrid)
	for _, pt := range []struct{ x, y int }{
		{clickX, g.list.y - 1},
		{clickX, g.list.y + g.list.h},
		{g.list.x - 1, g.list.y},
		{g.list.x + g.list.w, g.list.y},
	} {
		if _, hit := p.axqlRowAt(ag, g, 0, pt.x, pt.y); hit {
			t.Fatalf("axqlRowAt unexpectedly matched clipped coordinate (%d,%d) for list=%+v", pt.x, pt.y, g.list)
		}
	}
	beforeCursor := rs.rowCursor
	// Click past the rendered hint text on promptY (y == g.list.y+g.list.h) so no hint matches.
	blankPromptX := g.list.x + g.list.w - 1
	if click(p, blankPromptX, g.list.y+g.list.h) || len(p.choice.Picked) != 0 {
		t.Fatalf("click below clipped list viewport opened Session: %+v", p.choice)
	}
	if rs.rowCursor != beforeCursor {
		t.Fatalf("click below clipped list viewport moved cursor %d -> %d", beforeCursor, rs.rowCursor)
	}

	// Header pull-in edge case: position viewport so top screen line is the first
	// data row of a group whose header sits at displayIdx-1 (just above rowTop).
	pullDisp := -1
	for i := 2; i < len(fp.display)-g.list.h+1; i++ {
		if !fp.display[i].isHeader && fp.display[i-1].isHeader {
			pullDisp = i
			break
		}
	}
	if pullDisp < 0 {
		t.Fatal("could not find group first-row candidate for header pull-in test")
	}
	pullData := fp.display[pullDisp].dataIdx
	pullKey := resp.SessionKeys[pullData]
	rs.rowTop = pullDisp
	rs.rowCursor = fp.display[pullDisp+1].dataIdx
	if rs.rowCursor < 0 {
		rs.rowCursor = len(resp.Rows) - 1
	}
	p.lastClickKey = ""

	// Click 1 at top screen line selects pullData and fixGridScroll pulls its header into y = g.list.y.
	if click(p, clickX, g.list.y) || len(p.choice.Picked) != 0 {
		t.Fatalf("first click on top grouped row opened Session: %+v", p.choice)
	}
	if rs.rowCursor != pullData || rs.rowTop != pullDisp-1 {
		t.Fatalf("header pull-in unexpected state: cursor=%d (want %d) rowTop=%d (want %d)",
			rs.rowCursor, pullData, rs.rowTop, pullDisp-1)
	}

	// Click 2 at the SAME coordinate (g.list.y) now lands on the pulled-in group header -> MUST be rejected!
	if click(p, clickX, g.list.y) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("second click on pulled-in header was not rejected: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}

	// Double-clicking the row at its new shifted position (g.list.y+1) opens exact pullKey.
	if !doubleClickAt(p, clickX, g.list.y+1) || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != pullKey {
		t.Fatalf("double-click at shifted position opened %+v, want exact %q", p.choice.Picked, pullKey)
	}
}

func TestAXQLMouseStaleReleaseDragAndIdentityChangeNoStaleDoubleClick(t *testing.T) {
	p := newGroupedMouseTestPicker(t, 6)
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{groupID: "host_harness"}, true, true) {
		t.Fatalf("activate grouped sessions_live failed: %q", p.axql.errText)
	}
	p.sc.cols, p.sc.rows = 120, 36
	_ = p.frameLines()

	rs := p.axql.activeResult()
	fp := rs.formattedPage()
	g := p.geometry()
	clickX := g.list.x + 4

	var dataDisps []int
	for i, item := range fp.display {
		if !item.isHeader {
			dataDisps = append(dataDisps, i)
		}
	}
	if len(dataDisps) < 3 {
		t.Fatalf("expected >= 3 grouped data rows, got %d", len(dataDisps))
	}
	dispA, dispB := dataDisps[0], dataDisps[1]
	dataA, dataB := fp.display[dispA].dataIdx, fp.display[dispB].dataIdx
	yA := g.list.y + dispA
	keyA := rs.pages[0].SessionKeys[dataA]

	// 1. In-place row/key swap between mouseDown and mouseUp rejects release even when Click 1 primed double-click.
	if click(p, clickX, yA) || p.lastClickKey == "" {
		t.Fatalf("priming click on row A failed: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}
	pointer(p, mouseDown, clickX, yA)
	pg := &rs.pages[0]
	pg.Rows[dataA], pg.Rows[dataB] = pg.Rows[dataB], pg.Rows[dataA]
	pg.Keys[dataA], pg.Keys[dataB] = pg.Keys[dataB], pg.Keys[dataA]
	pg.SessionKeys[dataA], pg.SessionKeys[dataB] = pg.SessionKeys[dataB], pg.SessionKeys[dataA]
	if pointer(p, mouseUp, clickX, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("stale release after in-place row swap survived: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}
	// Restore swap cleanly.
	pg.Rows[dataA], pg.Rows[dataB] = pg.Rows[dataB], pg.Rows[dataA]
	pg.Keys[dataA], pg.Keys[dataB] = pg.Keys[dataB], pg.Keys[dataA]
	pg.SessionKeys[dataA], pg.SessionKeys[dataB] = pg.SessionKeys[dataB], pg.SessionKeys[dataA]

	// 2. Named-view refresh (replacing axqlResultSet with frozen clock) between mouseDown and mouseUp rejects release.
	if click(p, clickX, yA) || p.lastClickKey == "" {
		t.Fatal("priming click before refresh failed")
	}
	pointer(p, mouseDown, clickX, yA)
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{groupID: "host_harness"}, true, true) {
		t.Fatalf("refresh activate failed: %q", p.axql.errText)
	}
	if pointer(p, mouseUp, clickX, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("stale release survived result replacement: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}

	// 3. External rowTop / rowCursor mutation between mouseDown and mouseUp rejects release.
	rs = p.axql.activeResult()
	if click(p, clickX, yA) || p.lastClickKey == "" {
		t.Fatal("priming click before scroll mutation failed")
	}
	pointer(p, mouseDown, clickX, yA)
	rs.rowTop++
	if pointer(p, mouseUp, clickX, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("stale release survived external rowTop change: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}
	rs.rowTop = 0

	if click(p, clickX, yA) || p.lastClickKey == "" {
		t.Fatal("priming click before cursor mutation failed")
	}
	pointer(p, mouseDown, clickX, yA)
	rs.rowCursor = dataB
	if pointer(p, mouseUp, clickX, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("stale release survived cursor mutation: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}

	// 4. Click -> keyboard/wheel movement -> click back must NOT trigger stale double-click.
	if click(p, clickX, yA) {
		t.Fatal("first click opened")
	}
	p.handle(ev{t: evRune, r: 'j'})
	p.handle(ev{t: evRune, r: 'k'})
	if click(p, clickX, yA) || len(p.choice.Picked) != 0 {
		t.Fatalf("click after keyboard movement fired stale double-click: %+v", p.choice)
	}
	p.handleMouse(mouseEvent{x: clickX, y: yA, button: 1, action: mouseWheel})
	p.handleMouse(mouseEvent{x: clickX, y: yA, button: 0, action: mouseWheel})
	if click(p, clickX, yA) || len(p.choice.Picked) != 0 {
		t.Fatalf("click after wheel movement fired stale double-click: %+v", p.choice)
	}

	// 5. Drag away and back (or out of g.list) during second click must NOT fire double-click.
	p.lastClickKey = ""
	if click(p, clickX, yA) || p.lastClickKey == "" {
		t.Fatal("priming click before drag failed")
	}
	pointer(p, mouseDown, clickX, yA)
	pointer(p, mouseDrag, clickX, yA+1)
	pointer(p, mouseDrag, clickX, yA)
	if pointer(p, mouseUp, clickX, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("drag away-and-back fired double-click: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}

	// Horizontal release drift past tolerance (>2 cells) must NOT fire double-click.
	if click(p, clickX, yA) || p.lastClickKey == "" {
		t.Fatal("priming click before horizontal drift failed")
	}
	pointer(p, mouseDown, clickX, yA)
	if pointer(p, mouseUp, clickX+3, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("horizontal drift >2 fired double-click: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}

	// Release outside left boundary of g.list (even within dx <= 2) must NOT fire double-click.
	if g.list.x > 0 {
		if click(p, g.list.x, yA) || p.lastClickKey == "" {
			t.Fatal("priming click at left list edge failed")
		}
		pointer(p, mouseDown, g.list.x, yA)
		if pointer(p, mouseUp, g.list.x-1, yA) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
			t.Fatalf("release outside g.list left edge fired double-click: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
		}
	}

	// 6. Genuine double-click with slight horizontal jitter (dx == 2, same row) DOES open exact Session.
	p.lastClickKey = ""
	if click(p, clickX, yA) {
		t.Fatal("first click opened")
	}
	pointer(p, mouseDown, clickX, yA)
	if !pointer(p, mouseUp, clickX+2, yA) || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != keyA {
		t.Fatalf("valid double-click with dx=2 drift failed: picked=%+v want=%q", p.choice.Picked, keyA)
	}
	p.choice = Choice{}

	// 7. Result-set switch and page switch invalidate both stale release and stale double-click.
	respPage0 := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntitySessions,
		Columns:     []string{"id", "name"},
		Rows:        [][]any{{"s01", "sess-01"}, {"s02", "sess-02"}},
		Keys:        []string{"s01", "s02"},
		SessionKeys: []string{"s01", "s02"},
		Total:       4,
		PageSize:    2,
		HasMore:     true,
		NextCursor:  "p2",
	}
	respPage1 := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntitySessions,
		Columns:     []string{"id", "name"},
		Rows:        [][]any{{"s04", "sess-04"}, {"s05", "sess-05"}},
		Keys:        []string{"s04", "s05"},
		SessionKeys: []string{"s04", "s05"},
		Total:       4,
		PageSize:    2,
	}
	respOther := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntitySessions,
		Columns:     []string{"id", "name"},
		Rows:        [][]any{{"s05", "sess-05"}},
		Keys:        []string{"s05"},
		SessionKeys: []string{"s05"},
		Total:       1,
		PageSize:    2,
	}
	p.axql.results = []axqlResultSet{
		{
			stmtIndex: 0,
			stmtTotal: 2,
			stmt:      axql.StatementSlice{Text: "SELECT id, name FROM sessions"},
			pages:     []service.AXQLResponse{respPage0, respPage1},
			pageIdx:   0,
		},
		{
			stmtIndex: 1,
			stmtTotal: 2,
			stmt:      axql.StatementSlice{Text: "SELECT id, name FROM sessions WHERE id = 's05'"},
			pages:     []service.AXQLResponse{respOther},
			pageIdx:   0,
		},
	}
	p.axql.resultIdx = 0
	_ = p.frameLines()
	g = p.geometry()

	// Click row 0 on page 0 -> switch to page 1 (without cancelMouse) -> click row 0 must NOT double-click open s04!
	if click(p, g.list.x+4, g.list.y) || p.lastClickKey == "" {
		t.Fatal("page 0 row 0 click failed")
	}
	p.axql.results[0].pageIdx = 1
	if click(p, g.list.x+4, g.list.y) || len(p.choice.Picked) != 0 {
		t.Fatalf("page change fired stale double-click on row 0: %+v", p.choice)
	}

	// Switch to result 1 (without cancelMouse) -> click row 0 must NOT double-click open s05!
	p.axql.resultIdx = 1
	if click(p, g.list.x+4, g.list.y) || len(p.choice.Picked) != 0 {
		t.Fatalf("result-set switch fired stale double-click on row 0: %+v", p.choice)
	}

	// Dismissing AXQL results between mouseDown and mouseUp rejects release cleanly.
	pointer(p, mouseDown, g.list.x+4, g.list.y)
	p.dismissAXQLResults()
	if pointer(p, mouseUp, g.list.x+4, g.list.y) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
		t.Fatalf("stale release survived dismissAXQLResults: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
	}
}

func TestAXQLMousePreservesBannerClippingUngroupedAndNoSyntheticSessionAction(t *testing.T) {
	t.Run("update banner offset clipping and no synthetic open", func(t *testing.T) {
		p := newGroupedMouseTestPicker(t, 4)
		p.sc.cols, p.sc.rows = 80, 26
		p.AXQL = func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			return service.AXQLResponse{
				Kind:            string(axql.StmtUpdate),
				Entity:          axql.EntitySessions,
				Columns:         []string{"id", "name"},
				Rows:            [][]any{{"s01", "sess-01"}, {"s02", "sess-02"}, {"s03", "sess-03"}},
				Keys:            []string{"s01", "s02", "s03"},
				SessionKeys:     []string{"s01", "s02", "s03"},
				Total:           3,
				RequiresConfirm: true,
				Confirm:         "tok-banner",
				Preview:         strings.Repeat("Archive matched stopped sessions before confirming ", 3),
			}, nil
		}
		openInlineAXQL(p, "UPDATE sessions SET status = 'archived' WHERE id IN ('s01','s02','s03')")
		p.handle(ev{t: evShiftEnter})
		_ = p.frameLines()

		g := p.geometry()
		bannerH := p.gridBannerHeight(g)
		if bannerH < 2 {
			t.Fatalf("expected wrapped multi-line UPDATE banner >= 2 lines, got %d (list=%+v)", bannerH, g.list)
		}
		rs := p.axql.activeResult()
		clickX := g.list.x + 4

		// Clicking any banner line is rejected.
		rs.rowCursor = 2
		for r := range bannerH {
			if click(p, clickX, g.list.y+r) || doubleClickAt(p, clickX, g.list.y+r) {
				t.Fatalf("banner row %d click opened Session", r)
			}
			if rs.rowCursor != 2 || p.gesture.target != "" || p.lastClickKey != "" {
				t.Fatalf("banner row %d click mutated state: cursor=%d gesture=%q lastClick=%q",
					r, rs.rowCursor, p.gesture.target, p.lastClickKey)
			}
		}

		// Clicking offset data row selects exact row, and double-click performs NO synthetic Session action.
		row1Y := g.list.y + bannerH + 1
		if click(p, clickX, row1Y) || rs.rowCursor != 1 {
			t.Fatalf("banner-offset data row click failed: cursor=%d want 1", rs.rowCursor)
		}
		if doubleClickAt(p, clickX, row1Y) || len(p.choice.Picked) != 0 || p.lastClickKey != "" {
			t.Fatalf("double-click on UPDATE preview triggered synthetic Session action: picked=%+v lastClick=%q", p.choice.Picked, p.lastClickKey)
		}

		// Blank line below last data row is rejected.
		if blankY := g.list.y + bannerH + 3; blankY < g.list.y+g.list.h {
			if click(p, clickX, blankY) || rs.rowCursor != 1 || p.gesture.target != "" {
				t.Fatalf("blank row below UPDATE data rows mutated state: cursor=%d gesture=%q", rs.rowCursor, p.gesture.target)
			}
		}

		// Banner height change between mouseDown and mouseUp rejects release.
		pointer(p, mouseDown, clickX, row1Y)
		rs.pages[0].Preview = "Short"
		if pointer(p, mouseUp, clickX, row1Y) || p.lastClickKey != "" {
			t.Fatalf("stale release survived banner height change: lastClick=%q", p.lastClickKey)
		}
	})

	t.Run("grouped non-session host view rejects headers and never opens synthetic Session", func(t *testing.T) {
		p := newGroupedMouseTestPicker(t, 4)
		if !p.activateNamedViewWithControls(pickerview.ViewHostsOverview, namedViewControls{groupID: pickerview.GroupStatus}, true, true) {
			t.Fatalf("activate grouped hosts_overview failed: %q", p.axql.errText)
		}
		_ = p.frameLines()

		rs := p.axql.activeResult()
		resp, _ := p.axql.currentResp()
		fp := rs.formattedPage()
		if !fp.grouped || len(resp.Rows) < 2 {
			t.Fatalf("expected grouped hosts_overview: grouped=%v rows=%d", fp.grouped, len(resp.Rows))
		}
		g := p.geometry()
		clickX := g.list.x + 4

		// Header row 0 rejected.
		if click(p, clickX, g.list.y) || rs.rowCursor != 0 || p.gesture.target != "" {
			t.Fatalf("host group header click was not rejected: cursor=%d gesture=%q", rs.rowCursor, p.gesture.target)
		}

		// Find second data row across group headers and verify click selects it, double-click does NOT open.
		targetDisp := -1
		for i, item := range fp.display {
			if !item.isHeader && item.dataIdx == 1 {
				targetDisp = i
				break
			}
		}
		if targetDisp < 0 {
			t.Fatal("missing host data row 1 in display rows")
		}
		if click(p, clickX, g.list.y+targetDisp) || rs.rowCursor != 1 {
			t.Fatalf("host grouped row click failed: cursor=%d want 1", rs.rowCursor)
		}
		if doubleClickAt(p, clickX, g.list.y+targetDisp) || len(p.choice.Picked) != 0 || p.axql.errText != "" || p.lastClickKey != "" {
			t.Fatalf("double-click on grouped hosts row triggered synthetic Session action: picked=%+v err=%q lastClick=%q",
				p.choice.Picked, p.axql.errText, p.lastClickKey)
		}
	})

	t.Run("normal ungrouped AXQL selection and double-click across layouts", func(t *testing.T) {
		for _, layout := range []string{"stacked", "side-by-side"} {
			t.Run(layout, func(t *testing.T) {
				p := newGroupedMouseTestPicker(t, 4)
				p.layout = layout
				if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{}, true, true) {
					t.Fatalf("activate ungrouped sessions_live failed: %q", p.axql.errText)
				}
				_ = p.frameLines()

				rs := p.axql.activeResult()
				resp, _ := p.axql.currentResp()
				fp := rs.formattedPage()
				if fp.grouped {
					t.Fatal("expected ungrouped formatted page")
				}
				g := p.geometry()
				clickX := g.list.x + 4

				// Click row 2 selects exact data row 2 without opening.
				if click(p, clickX, g.list.y+2) || len(p.choice.Picked) != 0 || rs.rowCursor != 2 {
					t.Fatalf("%s: ungrouped single click failed: cursor=%d picked=%+v", layout, rs.rowCursor, p.choice.Picked)
				}
				// Blank line below row 3 is rejected.
				if click(p, clickX, g.list.y+len(resp.Rows)) || rs.rowCursor != 2 || p.lastClickKey != "" {
					t.Fatalf("%s: ungrouped blank line click mutated state: cursor=%d lastClick=%q", layout, rs.rowCursor, p.lastClickKey)
				}
				// Double-click row 1 opens exact Session at index 1.
				wantKey := resp.SessionKeys[1]
				if !doubleClickAt(p, clickX, g.list.y+1) || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != wantKey {
					t.Fatalf("%s: ungrouped double-click opened %+v, want %q", layout, p.choice.Picked, wantKey)
				}
			})
		}
	})
}
