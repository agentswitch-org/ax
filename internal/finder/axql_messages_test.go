package finder

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func newIsolatedMessagePicker(t *testing.T, sessions []session.Session, axqlFn func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error)) *picker {
	t.Helper()
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.AXQL = axqlFn
	return p
}

func runAXQLTrigger(t *testing.T, p *picker, trigger func() bool, events ...ev) (opened bool, frame string) {
	t.Helper()
	p.sc.lastFrame = nil
	need := len(events) + 16
	if p.sc.events == nil || cap(p.sc.events) < need {
		p.sc.events = make(chan ev, need)
	} else {
		for len(p.sc.events) > 0 {
			<-p.sc.events
		}
	}
	for _, e := range events {
		p.sc.events <- e
	}
	renderIf := func() {
		if p.sc != nil && p.sc.out != nil && !p.axql.ed.inPaste {
			p.sc.render(p.frameLines())
		}
	}
	var axqlFrame string
	captureAXQL := func() {
		if (p.axql.open || p.axqlResultsActive()) && p.sc != nil && len(p.sc.lastFrame) > 0 {
			axqlFrame = view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
		}
	}
	if trigger() {
		renderIf()
		captureAXQL()
		if axqlFrame != "" {
			return true, axqlFrame
		}
		return true, view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
	}
	renderIf()
	captureAXQL()
	for len(p.sc.events) > 0 {
		e := <-p.sc.events
		if p.handle(e) {
			opened = true
			renderIf()
			captureAXQL()
			break
		}
		renderIf()
		captureAXQL()
	}
	if axqlFrame != "" {
		return opened, axqlFrame
	}
	return opened, view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
}

func TestAXQLMessagesRefreshInventoryOnMiss(t *testing.T) {
	p := newIsolatedMessagePicker(t, nil, func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{Kind: "select", Entity: "messages", Columns: []string{"content"},
			Keys: []string{"msg:1"}, SessionKeys: []string{"fresh"}, Rows: [][]any{{"new turn"}}, Total: 1}, nil
	})
	p.ReindexLocal = func() HostUpdate {
		return HostUpdate{Sessions: []session.Session{{Details: session.Details{ID: "fresh", Harness: "claude", Dir: "/src"}}}}
	}
	evs := append(typeRunes("SELECT content FROM messages"), ev{t: evShiftEnter}, ev{t: evEnter})
	opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, evs...)
	if !opened || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "fresh" || !strings.Contains(frame, "Host: local") {
		t.Fatalf("failed to visit a new local Session: %+v\n%s", p.choice.Picked, frame)
	}
}

func TestAXQLMessagesNavigationPagingDirectOpenAndCallers(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "remote-bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}, Host: "peer1"},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "s2", Name: "local-s2-decoy", Harness: "codex", Dir: "/src/decoy", Last: now.Add(-3 * time.Minute)}},
	}

	pageCalls := 0
	mockAXQL := func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if allowWrite {
			t.Fatalf("message SELECT unexpectedly requested allowWrite=true: %+v", req)
		}
		pageCalls++
		switch req.Cursor {
		case "":
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"role", "content"},
				Rows:        [][]any{{"user", "first hit referencing s3"}, {"assistant", "second hit on remote"}},
				Keys:        []string{"s3", "s1"}, // deliberately collides with other Session IDs to prove Keys is never used!
				SessionKeys: []string{"s1", "peer1/s2"},
				Total:       3,
				PageSize:    2,
				HasMore:     true,
				NextCursor:  "p2",
			}, nil
		case "p2":
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"role", "content"},
				Rows:        [][]any{{"user", "third hit on page two"}},
				Keys:        []string{"s2"}, // unique across pages, still collides with decoy Session ID to prove Keys is never used
				SessionKeys: []string{"s3"},
				Total:       3,
				PageSize:    2,
				HasMore:     false,
			}, nil
		default:
			return service.AXQLResponse{}, errors.New("unexpected cursor " + req.Cursor)
		}
	}

	p := newIsolatedMessagePicker(t, sessions, mockAXQL)
	p.axqlPageSize = 2

	// 1. Ad hoc message query: visible selected row, j/k and arrow movement, pagination, and Enter opens exact Session via SessionKeys (never Keys or row text).
	const msgSQL = "SELECT role, content FROM messages WHERE content LIKE %hit%"
	evs := append(typeRunes(msgSQL), ev{t: evShiftEnter})
	evs = append(evs, ev{t: evDown})         // row 0 -> row 1 (peer1/s2)
	evs = append(evs, ev{t: evUp})           // row 1 -> row 0 (s1)
	evs = append(evs, ev{t: evRune, r: 'j'}) // row 0 -> row 1 (peer1/s2)
	evs = append(evs, ev{t: evRune, r: 'k'}) // row 1 -> row 0 (s1)
	evs = append(evs, ev{t: evRune, r: 'j'}) // row 0 -> row 1 (peer1/s2)
	evs = append(evs, ev{t: evEnter})        // open peer1/s2 (must NOT open local-s2-decoy or s1 from Keys!)
	opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, evs...)
	if !opened {
		t.Fatalf("Enter on message row did not open Session:\n%s", frame)
	}
	if len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "peer1/s2" || p.choice.Picked[0].Name != "remote-bravo" {
		t.Fatalf("opened wrong Session = %+v, want peer1/s2 (remote-bravo)", p.choice.Picked)
	}
	if !strings.Contains(frame, "› ") || !strings.Contains(frame, "open (Enter)") || !strings.Contains(frame, "apply (a)") {
		t.Fatalf("message results frame missing selected marker or controls:\n%s", frame)
	}
	if p.axqlLastQuery != msgSQL {
		t.Fatalf("draft not preserved after Enter open: %q", p.axqlLastQuery)
	}

	// 2. Paginate to page 2 (]), then back ([), then forward (]) using cached page, and open row on page 2 (s3).
	p.dismissAXQLResults()
	p.choice = Choice{}
	beforeCalls := pageCalls
	evs2 := []ev{
		{t: evShiftEnter},
		{t: evRune, r: ']'},
		{t: evRune, r: '['},
		{t: evRune, r: ']'},
		{t: evEnter},
	}
	opened, frame = runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, evs2...)
	if !opened || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s3" {
		t.Fatalf("page-2 message Enter open = opened=%v choice=%+v\n%s", opened, p.choice.Picked, frame)
	}
	if pageCalls-beforeCalls != 2 {
		t.Fatalf("cached page 2 was refetched unexpectedly: calls=%d want 2", pageCalls-beforeCalls)
	}
	if !strings.Contains(frame, "rows 3-3 of 3") || !strings.Contains(frame, "page 2") {
		t.Fatalf("page-2 summary missing:\n%s", frame)
	}

	// 3. Callers: toolbar click cycleNavControl("axql") and Locations sidebar keys.Query both open inline workspace and propagate open.
	p.dismissAXQLResults()
	p.choice = Choice{}
	opened, _ = runAXQLTrigger(t, p, func() bool { return p.cycleNavControl("axql") }, ev{t: evShiftEnter}, ev{t: evEnter})
	if !opened || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s1" {
		t.Fatalf("cycleNavControl(axql) open = opened=%v choice=%+v", opened, p.choice.Picked)
	}

	p.dismissAXQLResults()
	p.choice = Choice{}
	p.locations.focused = true
	opened, _ = runAXQLTrigger(t, p, func() bool {
		return p.handleLocationKey(ev{t: evRune, r: ';'})
	}, ev{t: evShiftEnter}, ev{t: evEnter})
	if !opened || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s1" {
		t.Fatalf("Locations sidebar AXQL->Enter open = opened=%v choice=%+v", opened, p.choice.Picked)
	}

	// 4. Hint bar control click on "open (Enter)" opens selected message row while clicking a row only selects.
	p.dismissAXQLResults()
	p.choice = Choice{}
	p.locations.focused = false
	openInlineAXQL(p, msgSQL)
	p.runAXQLQuery()
	_ = p.frameLines()
	g := p.geometry()
	// Click row 1 (y = g.list.y + 1): selects row 1 without opening.
	clickRow := ev{t: evMouse, m: mouseEvent{x: g.list.x + 2, y: g.list.y + 1, button: 0, action: mouseDown}}
	upRow := ev{t: evMouse, m: mouseEvent{x: g.list.x + 2, y: g.list.y + 1, button: 0, action: mouseUp}}
	if p.handle(clickRow) || p.handle(upRow) || len(p.choice.Picked) != 0 || p.axql.activeResult().rowCursor != 1 {
		t.Fatalf("clicking message row should select without opening: choice=%+v cursor=%d", p.choice.Picked, p.axql.activeResult().rowCursor)
	}
	// Click primary hint bar control "open (Enter)" at (g.header.x + 2, g.promptY): opens peer1/s2.
	clickOpen := ev{t: evMouse, m: mouseEvent{x: g.header.x + 3, y: g.promptY, button: 0, action: mouseDown}}
	upOpen := ev{t: evMouse, m: mouseEvent{x: g.header.x + 3, y: g.promptY, button: 0, action: mouseUp}}
	p.handle(clickOpen)
	if !p.handle(upOpen) || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "peer1/s2" {
		t.Fatalf("clicking open (Enter) hint control failed: choice=%+v", p.choice.Picked)
	}
}

func TestAXQLMessagesStaleHostMismatchUnavailableAndDraftPreserved(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "local-only", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "remote-only", Harness: "codex", Dir: "/src/b", Last: now}, Host: "peer1"},
		{Details: session.Details{ID: "s-obs", Name: "observed-omp", Harness: "omp", Dir: "/src/c", Last: now}, ObservedOnly: true},
	}

	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})

	const draft = "SELECT content FROM messages WHERE role = 'user'"

	cases := []struct {
		name      string
		response  service.AXQLResponse
		wantInErr string
	}{
		{
			name: "missing_session_keys_never_uses_message_keys",
			response: service.AXQLResponse{
				Kind:    string(axql.StmtSelect),
				Entity:  axql.EntityMessages,
				Columns: []string{"content"},
				Rows:    [][]any{{"hello"}},
				Keys:    []string{"s1"},
				Total:   1,
			},
			wantInErr: "missing Session keys",
		},
		{
			name: "empty_session_key",
			response: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"hello"}},
				Keys:        []string{"m1"},
				SessionKeys: []string{""},
				Total:       1,
			},
			wantInErr: "no valid Session key",
		},
		{
			name: "stale_absent_session_never_substitutes",
			response: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"gone"}},
				Keys:        []string{"m2"},
				SessionKeys: []string{"deleted-session"},
				Total:       1,
			},
			wantInErr: "no longer available",
		},
		{
			name: "other_host_never_matches_local_id",
			response: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"remote hit"}},
				Keys:        []string{"m3"},
				SessionKeys: []string{"peer2/s1"},
				Total:       1,
			},
			wantInErr: "no longer available",
		},
		{
			name: "local_id_never_matches_remote_session",
			response: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"local hit"}},
				Keys:        []string{"m4"},
				SessionKeys: []string{"s2"},
				Total:       1,
			},
			wantInErr: "no longer available",
		},
		{
			name: "omp_view_only_check_selection_refused",
			response: service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"omp hit"}},
				Keys:        []string{"m5"},
				SessionKeys: []string{"s-obs"},
				Total:       1,
			},
			wantInErr: "cannot control a journal or process observation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp = tc.response
			p.choice = Choice{}
			p.axqlLastQuery = draft
			opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evEnter}, ev{t: evEsc})
			if opened || len(p.choice.Picked) != 0 {
				t.Fatalf("expected open refusal, got opened=%v choice=%+v", opened, p.choice.Picked)
			}
			if !strings.Contains(frame, tc.wantInErr) {
				t.Fatalf("expected %q in frame:\n%s", tc.wantInErr, frame)
			}
			if p.axqlLastQuery != draft {
				t.Fatalf("draft lost after error: %q", p.axqlLastQuery)
			}
		})
	}

	// Moving cursor from a stale row (row 0) to a valid row (row 1) clears the stale error and opens row 1 cleanly.
	resp = service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Columns:     []string{"content"},
		Rows:        [][]any{{"stale row"}, {"valid row"}},
		Keys:        []string{"m-stale", "m-ok"},
		SessionKeys: []string{"stale-id", "s1"},
		Total:       2,
	}
	p.choice = Choice{}
	p.axqlLastQuery = draft
	opened, _ := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) },
		ev{t: evShiftEnter},
		ev{t: evEnter},        // fails on row 0 (stale-id)
		ev{t: evRune, r: 'j'}, // moves to row 1 (s1), clears error
		ev{t: evEnter},        // opens s1
	)
	if !opened || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s1" {
		t.Fatalf("move-after-stale-error failed: opened=%v choice=%+v", opened, p.choice.Picked)
	}

	// 0-row messages result: no open (Enter) button and Enter does not open or exit.
	p.dismissAXQLResults()
	resp = service.AXQLResponse{
		Kind:    string(axql.StmtSelect),
		Entity:  axql.EntityMessages,
		Columns: []string{"content"},
		Rows:    [][]any{},
		Total:   0,
	}
	p.choice = Choice{}
	p.axqlLastQuery = draft
	opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evEnter}, ev{t: evEsc})
	if opened || len(p.choice.Picked) != 0 {
		t.Fatalf("0-row messages Enter unexpectedly opened: %+v", p.choice.Picked)
	}
	if strings.Contains(frame, "open (Enter)") || !strings.Contains(frame, "No row selected") {
		t.Fatalf("0-row messages frame unexpected:\n%s", frame)
	}

	// Unavailable mux inventory during resumeLocations keeps user in Results with error and draft preserved.
	pMux := newIsolatedMessagePicker(t, sessions[:1], func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntityMessages,
			Columns:     []string{"content"},
			Rows:        [][]any{{"needs mux"}},
			Keys:        []string{"m1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		}, nil
	})
	pMux.Config.Mux = "tmux"
	pMux.mx = mux.New("tmux")
	pMux.locations.scope = "tmux:test"
	pMux.locations.unavailable = true
	pMux.axqlLastQuery = draft
	opened, frame = runAXQLTrigger(t, pMux, func() bool { return pMux.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evEnter}, ev{t: evEsc})
	if opened || len(pMux.choice.Picked) != 0 || !strings.Contains(frame, "inventory is unavailable") || pMux.axqlLastQuery != draft {
		t.Fatalf("unavailable mux open should stay in Results with error and draft: opened=%v draft=%q\n%s", opened, pMux.axqlLastQuery, frame)
	}
}

func TestAXQLMessagesDeduplicatedFilterAcrossPagesRefreshAndErrors(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "remote-bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}, Host: "peer1"},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "s4", Name: "unmatched", Harness: "claude", Dir: "/src/d", Last: now.Add(-3 * time.Minute)}},
	}

	var requestedCursors []string
	var staleOnPage2 bool
	mockAXQL := func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		requestedCursors = append(requestedCursors, req.Cursor)
		switch req.Cursor {
		case "":
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"}, // projection omits session_id, session_id, host!
				Rows:        [][]any{{"m1"}, {"m2"}, {"m3"}},
				Keys:        []string{"msg-1", "msg-2", "msg-3"},
				SessionKeys: []string{"s1", "s1", "peer1/s2"},
				Total:       7,
				PageSize:    3,
				HasMore:     true,
				NextCursor:  "c2",
			}, nil
		case "c2":
			if staleOnPage2 {
				return service.AXQLResponse{}, service.ErrAXQLStaleCursor
			}
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"m4"}, {"m5"}, {"m6"}},
				Keys:        []string{"msg-4", "msg-5", "msg-6"},
				SessionKeys: []string{"peer1/s2", "s3", "s1"},
				Total:       7,
				PageSize:    3,
				HasMore:     true,
				NextCursor:  "c3",
			}, nil
		case "c3":
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"content"},
				Rows:        [][]any{{"m7"}},
				Keys:        []string{"msg-7"},
				SessionKeys: []string{"s3"},
				Total:       7,
				PageSize:    3,
				HasMore:     false,
			}, nil
		default:
			return service.AXQLResponse{}, errors.New("unexpected cursor " + req.Cursor)
		}
	}

	p := newIsolatedMessagePicker(t, sessions, mockAXQL)
	p.axqlPageSize = 3
	const sql = "SELECT content FROM messages WHERE content LIKE %m%"

	// 1. Stale cursor mid-collection on 'a' preserves draft and leaves picker filter inactive.
	staleOnPage2 = true
	p.axqlLastQuery = sql
	opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'}, ev{t: evEsc})
	if opened || p.axqlFilter.active || p.axqlLastQuery != sql || !strings.Contains(frame, "stale") {
		t.Fatalf("stale cursor on 'a' did not preserve draft/filter: opened=%v active=%v draft=%q\n%s", opened, p.axqlFilter.active, p.axqlLastQuery, frame)
	}

	// 2. Navigate to page 2 (]), then press 'a': reuses pages 1..2 without refetching, fetches page 3, deduplicates across ALL pages.
	staleOnPage2 = false
	requestedCursors = nil
	opened, _ = runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) },
		ev{t: evShiftEnter},
		ev{t: evRune, r: ']'},
		ev{t: evRune, r: 'a'},
	)
	if opened {
		t.Fatal("'a' apply filter must not directly activate/open a Session")
	}
	if !slices.Equal(requestedCursors, []string{"", "c2", "c3"}) {
		t.Fatalf("unexpected paging sequence = %v, want [\"\" c2 c3]", requestedCursors)
	}
	wantOrder := []string{"s1", "peer1/s2", "s3"}
	if !p.axqlFilter.active || !slices.Equal(p.axqlFilter.keyOrder, wantOrder) {
		t.Fatalf("deduplicated filter keyOrder = %v, want %v", p.axqlFilter.keyOrder, wantOrder)
	}
	gotMatches := testMatchIDs(p)
	if len(gotMatches) != 3 || !slices.Contains(gotMatches, "s1") || !slices.Contains(gotMatches, "s2") || !slices.Contains(gotMatches, "s3") || slices.Contains(gotMatches, "s4") {
		t.Fatalf("filtered picker matches = %v, want {s1, s2(peer1), s3}", gotMatches)
	}

	// Existing matching Session selection semantics unchanged: Enter on filtered picker opens selected Session, Esc restores all 4 sessions.
	if !p.dispatch(keys.Open) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID == "s4" {
		t.Fatalf("normal Enter on filtered picker failed: choice=%+v", p.choice.Picked)
	}
	p.choice = Choice{}
	if !p.clearAXQLFilter() || len(testMatchIDs(p)) != 4 {
		t.Fatalf("Esc/clear did not restore full picker view: %v", testMatchIDs(p))
	}

	// 3. Background refresh via collectAllAXQLSessionKeys deduplicates message SessionKeys across pages.
	gotKeys, err := collectAllAXQLSessionKeys(context.Background(), mockAXQL, service.AXQLRequest{Query: sql})
	if err != nil || !slices.Equal(gotKeys, wantOrder) {
		t.Fatalf("collectAllAXQLSessionKeys(messages) = (%v, %v), want %v", gotKeys, err, wantOrder)
	}

	// 4. Malformed message pages during 'a' (missing SessionKeys, empty SessionKeys[i], entity drift) fail safely preserving draft.
	for _, tc := range []struct {
		name string
		resp service.AXQLResponse
	}{
		{
			name: "missing_session_keys",
			resp: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntityMessages, Columns: []string{"content"}, Rows: [][]any{{"x"}}, Keys: []string{"s1"}, Total: 1},
		},
		{
			name: "empty_session_key",
			resp: service.AXQLResponse{Kind: string(axql.StmtSelect), Entity: axql.EntityMessages, Columns: []string{"content"}, Rows: [][]any{{"x"}}, Keys: []string{"m1"}, SessionKeys: []string{""}, Total: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pBad := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return tc.resp, nil
			})
			pBad.axqlLastQuery = sql
			opened, _ := runAXQLTrigger(t, pBad, func() bool { return pBad.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'}, ev{t: evEsc})
			if opened || pBad.axqlFilter.active || pBad.axqlLastQuery != sql {
				t.Fatalf("%s unexpectedly applied or dropped draft: opened=%v active=%v draft=%q", tc.name, opened, pBad.axqlFilter.active, pBad.axqlLastQuery)
			}
		})
	}
}

func TestAXQLMessagesSavedQuerySanitizationAndNoRegressions(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}

	evilMsg := "evil\x1b]52;c;ZGF0YQ==\x07\u009b31m\u009d52;c;C1\u009c\x1b[2J\u202e\x01日本語界𠮷\r\nline2\u2028line3"
	mockAXQL := func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		if strings.Contains(req.Query, "FROM messages") {
			return service.AXQLResponse{
				Kind:        string(axql.StmtSelect),
				Entity:      axql.EntityMessages,
				Columns:     []string{"role", "content"},
				Rows:        [][]any{{"user", evilMsg}, {"assistant", "plain follow-up"}},
				Keys:        []string{"m1", "m2"},
				SessionKeys: []string{"s2", "s1"},
				Total:       2,
				PageSize:    25,
			}, nil
		}
		if strings.Contains(req.Query, "FROM locations") {
			return service.AXQLResponse{
				Kind:    string(axql.StmtSelect),
				Entity:  axql.EntityLocations,
				Columns: []string{"id", "name"},
				Rows:    [][]any{{"loc:1", "work"}},
				Keys:    []string{"loc:1"},
				Total:   1,
			}, nil
		}
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id", "name"},
			Rows:        [][]any{{"s1", "alpha"}},
			Keys:        []string{"row:s1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		}, nil
	}

	p := newIsolatedMessagePicker(t, sessions, mockAXQL)

	// 1. Save a messages query via queryfile, load via 'o' (Ctrl-O), run, verify savedName on both Enter open and 'a' filter.
	const savedSQL = "SELECT role, content FROM messages WHERE role = 'user'"
	if err := queryfile.Save("msg_hits", savedSQL, true); err != nil {
		t.Fatal(err)
	}
	if _, err := queryfile.Load("msg_hits"); err != nil {
		t.Fatal(err)
	}
	// Load saved query with Ctrl-O -> Enter (selects first saved query) -> Shift-Enter -> Enter opens s2.
	opened, frame := runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) },
		ev{t: evCtrl, r: 'o'},
		ev{t: evEnter},
		ev{t: evShiftEnter},
		ev{t: evEnter},
	)
	if !opened || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s2" {
		t.Fatalf("saved message query Enter open failed: opened=%v choice=%+v\n%s", opened, p.choice.Picked, frame)
	}
	if p.axqlLastSaved != "msg_hits" || p.axqlLastQuery != savedSQL {
		t.Fatalf("saved query state not preserved: saved=%q query=%q", p.axqlLastSaved, p.axqlLastQuery)
	}

	// Reopen and press 'a' on the saved message query -> filter preserves savedName.
	p.dismissAXQLResults()
	p.choice = Choice{}
	opened, _ = runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) }, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	if opened || !p.axqlFilter.active || p.axqlFilter.savedName != "msg_hits" || !slices.Equal(p.axqlFilter.keyOrder, []string{"s2", "s1"}) {
		t.Fatalf("saved message query apply failed: opened=%v filter=%+v", opened, p.axqlFilter)
	}
	if seg := view.StripANSI(p.axqlToolbarSegment()); !strings.Contains(seg, "axql:msg_hits:2") {
		t.Fatalf("toolbar segment = %q, want axql:msg_hits:2", seg)
	}
	p.clearAXQLFilter()

	// 2. Sanitization + narrow/wide viewport + horizontal pan on untrusted multiline/multibyte message text.
	for _, sz := range [][2]int{{40, 12}, {60, 16}, {80, 24}, {140, 40}} {
		p.dismissAXQLResults()
		p.sc.cols, p.sc.rows = sz[0], sz[1]
		p.axqlLastQuery = savedSQL
		_, _ = runAXQLTrigger(t, p, func() bool { return p.dispatch(keys.Query) },
			ev{t: evShiftEnter},
			ev{t: evRune, r: 'l'},
			ev{t: evRune, r: 'l'},
			ev{t: evRune, r: 'h'},
		)
		if len(p.sc.lastFrame) > sz[1] {
			t.Fatalf("%dx%d: height %d > %d", sz[0], sz[1], len(p.sc.lastFrame), sz[1])
		}
		joined := strings.Join(p.sc.lastFrame, "\n")
		for _, bad := range []string{"\x1b]52", "\x1b[2J", "\u009b", "\u009d", "\u009c", "\u202e", "\x01", "\x07", "\u2028"} {
			if strings.Contains(joined, bad) {
				t.Fatalf("%dx%d: untrusted sequence %q leaked into message frame", sz[0], sz[1], bad)
			}
		}
		sawMarker := false
		for i, ln := range p.sc.lastFrame {
			if w := view.Width(ln); w > sz[0] {
				t.Fatalf("%dx%d: line %d width %d > %d: %q", sz[0], sz[1], i, w, sz[0], view.StripANSI(ln))
			}
			if strings.Contains(view.StripANSI(ln), "› ") {
				sawMarker = true
			}
		}
		if !sawMarker {
			t.Fatalf("%dx%d: selected row marker lost:\n%s", sz[0], sz[1], view.StripANSI(joined))
		}
		p.handle(ev{t: evEsc})
	}

	// 3. No regressions: multi-statement { / } switches cleanly; sessions & messages advertise open/apply, locations disables both;
	// INSERT Enter stays newline and VISUAL controls remain intact.
	p.dismissAXQLResults()
	p.sc.cols, p.sc.rows = 100, 26
	p.choice = Choice{}
	const multiSQL = "SELECT id, name FROM sessions;\nSELECT id, name FROM locations;\nSELECT role, content FROM messages;"
	openInlineAXQL(p, multiSQL)
	// Select entire multi-statement script in VISUAL and run with Shift-Enter.
	p.axql.ed.enterVisual()
	p.axql.ed.moveVisual(p.axql.ed.moveBufferStart)
	p.runAXQLQuery()
	if len(p.axql.results) != 3 || p.axql.resultIdx != 0 {
		t.Fatalf("multi-statement results = %d idx=%d", len(p.axql.results), p.axql.resultIdx)
	}
	// Result 1/3 is non-aggregated sessions with SessionKeys: hint bar advertises open (Enter) and apply (a).
	resPlain1 := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(resPlain1, "open (Enter)") || !strings.Contains(resPlain1, "apply (a)") {
		t.Fatalf("sessions result missing open (Enter) or apply (a):\n%s", resPlain1)
	}
	// Result 2/3 is locations: Enter must NOT open and 'a' must be rejected with notice.
	p.handle(ev{t: evRune, r: '}'})
	resPlain2 := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if strings.Contains(resPlain2, "open (Enter)") || strings.Contains(resPlain2, "apply (a)") {
		t.Fatalf("locations result unexpectedly advertised Session controls:\n%s", resPlain2)
	}
	if p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 0 || p.handle(ev{t: evRune, r: 'a'}) || p.axqlFilter.active {
		t.Fatal("locations result unexpectedly allowed Enter or apply")
	}
	// Result 3/3 is messages: Enter opens s2!
	p.handle(ev{t: evRune, r: '}'})
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s2" {
		t.Fatalf("messages result 3/3 Enter failed: choice=%+v err=%q", p.choice.Picked, p.axql.errText)
	}

	// INSERT Enter inserts newline (not run); VISUAL Esc clears selection without closing.
	openInlineAXQL(p, "SELECT content")
	if p.handle(ev{t: evEnter}) || !p.axql.focused || p.axql.ed.text != "SELECT content\n" {
		t.Fatalf("INSERT Enter regressed: focused=%v text=%q", p.axql.focused, p.axql.ed.text)
	}
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'k'})
	if p.axql.ed.mode != axqlModeVisual || !p.axql.ed.hasIntentionalSelection() {
		t.Fatal("VISUAL selection regressed")
	}
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
		t.Fatal("VISUAL Esc did not clear selection and return to NORMAL without closing")
	}

	// Keep config/filepath imports cleanly exercised via isolated queryfile dir.
	_ = filepath.Clean(config.Default().Mux)
}
