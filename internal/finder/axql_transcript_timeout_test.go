package finder

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLTranscriptTimeoutBudgets(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}

	type observedCall struct {
		query      string
		cursor     string
		allowWrite bool
		remaining  time.Duration
	}

	var (
		mu    sync.Mutex
		calls []observedCall
	)
	record := func(ctx context.Context, req service.AXQLRequest, allowWrite bool) service.AXQLResponse {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Errorf("query %q invoked without context deadline", req.Query)
		}
		rem := time.Until(dl)
		mu.Lock()
		calls = append(calls, observedCall{query: req.Query, cursor: req.Cursor, allowWrite: allowWrite, remaining: rem})
		mu.Unlock()

		q, _ := axql.ParseWithOptions(req.Query, axql.ParseOptions{Limits: service.AXQLParseLimits()})
		if q != nil && q.Kind() == axql.StmtUpdate {
			return service.AXQLResponse{
				Kind:            string(axql.StmtUpdate),
				Entity:          axql.EntitySessions,
				Columns:         []string{"id"},
				Rows:            [][]any{{"s1"}},
				Keys:            []string{"s1"},
				Total:           1,
				RequiresConfirm: true,
				Confirm:         "tok-1",
			}
		}
		entity := axql.EntitySessions
		if q != nil && q.Entity() != "" {
			entity = q.Entity()
		}
		resp := service.AXQLResponse{
			Kind:     string(axql.StmtSelect),
			Entity:   entity,
			Columns:  []string{"id"},
			Rows:     [][]any{{"s1"}},
			Keys:     []string{entity + ":1"},
			Total:    2,
			PageSize: 1,
		}
		if axql.HasSessionOwner(entity) {
			resp.SessionKeys = []string{"s1"}
		}
		if req.Cursor == "" {
			resp.HasMore = true
			resp.NextCursor = "p2"
		} else {
			resp.Rows = [][]any{{"s2"}}
			resp.Keys = []string{entity + ":2"}
			if axql.HasSessionOwner(entity) {
				resp.SessionKeys = []string{"s2"}
			}
		}
		return resp
	}

	p := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		return record(ctx, req, allowWrite), nil
	})
	// Direct helper checks for default batch ceilings.
	if got := p.axqlBatchTimeoutFor(false); got != 30*time.Second {
		t.Fatalf("non-transcript batch timeout = %v, want 30s", got)
	}
	if got := p.axqlBatchTimeoutFor(true); got != 120*time.Second {
		t.Fatalf("transcript batch timeout = %v, want 120s", got)
	}

	assertRem := func(t *testing.T, label string, got, minWant, maxWant time.Duration) {
		t.Helper()
		if got < minWant || got > maxWant {
			t.Fatalf("%s deadline remaining = %v, want within [%v, %v]", label, got, minWant, maxWant)
		}
	}

	// 1. Non-transcript queries stay at 15s statement / 30s batch.
	for _, sql := range []string{
		"SELECT id FROM sessions",
		"SELECT id FROM locations",
		"UPDATE sessions SET status = 'archived' WHERE id = 's1'",
	} {
		calls = nil
		openInlineAXQL(p, sql)
		p.runAXQLQuery()
		if len(calls) != 1 {
			t.Fatalf("%q: got %d calls, want 1 (err=%q)", sql, len(calls), p.axql.errText)
		}
		assertRem(t, sql, calls[0].remaining, 10*time.Second, 16*time.Second)
	}

	// 2. Transcript reads (messages, session_activity, and JOINs touching either) use 60s.
	for _, sql := range []string{
		"SELECT role, content FROM messages WHERE content LIKE %cold%",
		"SELECT id, last_user_message FROM session_activity ORDER BY last_user_timestamp DESC",
		"SELECT s.id, sa.last_assistant_timestamp FROM sessions s JOIN session_activity sa ON s.id = sa.id WHERE sa.last_assistant_timestamp IS NOT NULL",
		"SELECT s.id, m.content FROM sessions s JOIN messages m ON s.id = m.session_id",
	} {
		calls = nil
		openInlineAXQL(p, sql)
		p.runAXQLQuery()
		if len(calls) != 1 {
			t.Fatalf("%q: got %d calls, want 1 (err=%q)", sql, len(calls), p.axql.errText)
		}
		assertRem(t, sql, calls[0].remaining, 50*time.Second, 61*time.Second)
	}

	// 3. Mixed batch gives non-transcript statement 15s and transcript statement 60s.
	calls = nil
	mixed := "SELECT id FROM sessions;\nSELECT role, content FROM messages;"
	openInlineAXQL(p, mixed)
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = 0
	p.axql.ed.cursor = len(mixed) - 1
	p.axql.ed.visualSelected = true
	p.runAXQLQuery()
	if len(calls) != 2 {
		t.Fatalf("mixed batch calls = %d, want 2 (err=%q)", len(calls), p.axql.errText)
	}
	assertRem(t, "mixed stmt 1 (sessions)", calls[0].remaining, 10*time.Second, 16*time.Second)
	assertRem(t, "mixed stmt 2 (messages)", calls[1].remaining, 50*time.Second, 61*time.Second)

	// 4. Results paging (nextAXQLPage), refresh (refreshActiveAXQLResult), and multi-page apply
	// preserve transcript (60s / 120s) vs non-transcript (15s / 30s) budgets.
	// Result 0 is sessions (non-transcript):
	calls = nil
	p.axql.resultIdx = 0
	p.nextAXQLPage()
	if len(calls) != 1 {
		t.Fatalf("sessions nextPage calls = %d, want 1", len(calls))
	}
	assertRem(t, "sessions nextPage", calls[0].remaining, 10*time.Second, 16*time.Second)
	calls = nil
	p.refreshActiveAXQLResult()
	if len(calls) != 1 {
		t.Fatalf("sessions refresh calls = %d, want 1", len(calls))
	}
	assertRem(t, "sessions refresh", calls[0].remaining, 10*time.Second, 16*time.Second)
	calls = nil
	if !p.applyAXQLFilterFromResults() {
		t.Fatalf("sessions applyAXQLFilterFromResults failed: %q", p.axql.errText)
	}
	if len(calls) != 1 {
		t.Fatalf("sessions apply extra page calls = %d, want 1", len(calls))
	}
	assertRem(t, "sessions apply batch", calls[0].remaining, 20*time.Second, 31*time.Second)
	p.clearAXQLFilter()

	// Re-run mixed batch to test Result 1 (messages, transcript):
	openInlineAXQL(p, mixed)
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = 0
	p.axql.ed.cursor = len(mixed) - 1
	p.axql.ed.visualSelected = true
	p.runAXQLQuery()
	calls = nil
	p.axql.resultIdx = 1
	p.nextAXQLPage()
	if len(calls) != 1 {
		t.Fatalf("messages nextPage calls = %d, want 1", len(calls))
	}
	assertRem(t, "messages nextPage", calls[0].remaining, 50*time.Second, 61*time.Second)
	calls = nil
	p.refreshActiveAXQLResult()
	if len(calls) != 1 {
		t.Fatalf("messages refresh calls = %d, want 1", len(calls))
	}
	assertRem(t, "messages refresh", calls[0].remaining, 50*time.Second, 61*time.Second)
	calls = nil
	if !p.applyAXQLFilterFromResults() {
		t.Fatalf("messages applyAXQLFilterFromResults failed: %q", p.axql.errText)
	}
	if len(calls) != 1 {
		t.Fatalf("messages apply extra page calls = %d, want 1", len(calls))
	}
	assertRem(t, "messages apply batch", calls[0].remaining, 100*time.Second, 121*time.Second)
	p.clearAXQLFilter()

	// 5. Injected axqlQueryTimeout / axqlBatchTimeout overrides still govern transcript queries.
	pInj := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		<-ctx.Done()
		return service.AXQLResponse{}, ctx.Err()
	})
	pInj.axqlQueryTimeout = 50 * time.Millisecond
	start := time.Now()
	openInlineAXQL(pInj, "SELECT content FROM messages")
	pInj.runAXQLQuery()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("injected query timeout ignored for transcript read: elapsed=%v", elapsed)
	}
	if !strings.Contains(pInj.axql.errText, "deadline") {
		t.Fatalf("injected query timeout errText = %q, want deadline", pInj.axql.errText)
	}

	pBatchInj := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		select {
		case <-time.After(35 * time.Millisecond):
			return service.AXQLResponse{
				Kind: string(axql.StmtSelect), Entity: axql.EntityMessages,
				Columns: []string{"content"}, Rows: [][]any{{"ok"}}, Keys: []string{"m1"}, SessionKeys: []string{"s1"}, Total: 1,
			}, nil
		case <-ctx.Done():
			return service.AXQLResponse{}, ctx.Err()
		}
	})
	pBatchInj.axqlBatchTimeout = 70 * time.Millisecond
	pBatchInj.axqlQueryTimeout = 5 * time.Second
	fiveMsgs := strings.Repeat("SELECT content FROM messages;\n", 5)
	openInlineAXQL(pBatchInj, fiveMsgs)
	pBatchInj.axql.ed.enterVisual()
	pBatchInj.axql.ed.visualAnchor = 0
	pBatchInj.axql.ed.cursor = len(fiveMsgs) - 1
	pBatchInj.axql.ed.visualSelected = true
	pBatchInj.runAXQLQuery()
	if len(pBatchInj.axql.results) >= 5 || !strings.Contains(pBatchInj.axql.errText, "deadline") {
		t.Fatalf("injected batch timeout ignored for transcript batch: results=%d err=%q", len(pBatchInj.axql.results), pBatchInj.axql.errText)
	}
}

// pipeFrameWatcher captures screen.draw output via an os.Pipe so tests can wait
// deterministically for rendered frames under -race without reading screen fields.
type pipeFrameWatcher struct {
	mu  sync.Mutex
	buf bytes.Buffer
	sig chan struct{}
}

func attachPipeWatcher(t *testing.T, p *picker) *pipeFrameWatcher {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origOut := p.sc.out
	p.sc.out = w
	pw := &pipeFrameWatcher{sig: make(chan struct{}, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tmp := make([]byte, 8192)
		for {
			n, readErr := r.Read(tmp)
			if n > 0 {
				pw.mu.Lock()
				pw.buf.Write(tmp[:n])
				pw.mu.Unlock()
				select {
				case pw.sig <- struct{}{}:
				default:
				}
			}
			if readErr != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		p.sc.out = origOut
		_ = w.Close()
		<-done
		_ = r.Close()
	})
	return pw
}

func (pw *pipeFrameWatcher) waitContains(t *testing.T, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		pw.mu.Lock()
		stripped := view.StripANSI(pw.buf.String())
		pw.mu.Unlock()
		if strings.Contains(stripped, substr) {
			return stripped
		}
		select {
		case <-pw.sig:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %q in rendered output; last output:\n%s", substr, stripped)
		}
	}
}

func (pw *pipeFrameWatcher) snapshotLen() int {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return pw.buf.Len()
}

func (pw *pipeFrameWatcher) waitAfterContains(t *testing.T, offset int, substr string, timeout time.Duration) string {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		pw.mu.Lock()
		raw := pw.buf.Bytes()
		var tail string
		if offset < len(raw) {
			tail = view.StripANSI(string(raw[offset:]))
		}
		pw.mu.Unlock()
		if strings.Contains(tail, substr) {
			return tail
		}
		select {
		case <-pw.sig:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %q after offset %d; tail:\n%s", substr, offset, tail)
		}
	}
}

func TestAXQLSlowTranscriptBusyStatusCancelResizeAndVisualPreservation(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}

	t.Run("insert_busy_resize_and_esc_cancel", func(t *testing.T) {
		ctxCanceled := make(chan struct{})
		releaseCancel := make(chan struct{})
		p := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			<-ctx.Done()
			close(ctxCanceled)
			<-releaseCancel
			return service.AXQLResponse{}, ctx.Err()
		})
		p.axqlBusyDelay = 10 * time.Millisecond
		p.sc.cols, p.sc.rows = 100, 30
		p.sc.events = make(chan ev, 16)
		pw := attachPipeWatcher(t, p)

		const sql = "SELECT role, content FROM messages WHERE content LIKE %cold%"
		openInlineAXQL(p, sql)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.runEventLoop(nil, func(Choice) error { return nil })
		}()

		p.sc.events <- ev{t: evShiftEnter}
		pw.waitContains(t, "Loading transcripts…", 2*time.Second)
		pw.waitContains(t, "cancel (Esc)", 2*time.Second)

		// Terminal resize while busy redraws cleanly without canceling the query.
		beforeResize := pw.snapshotLen()
		p.sc.events <- ev{t: evResize}
		pw.waitAfterContains(t, beforeResize, "Loading transcripts…", 2*time.Second)
		select {
		case <-ctxCanceled:
			t.Fatal("evResize unexpectedly canceled slow transcript query")
		default:
		}

		// Escape cancels the query, surfaces canceling status, and ignores duplicate Esc while unwinding.
		beforeCancel := pw.snapshotLen()
		p.sc.events <- ev{t: evEsc}
		select {
		case <-ctxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("evEsc did not cancel slow transcript query context")
		}
		pw.waitAfterContains(t, beforeCancel, "Canceling AXQL query…", 2*time.Second)
		p.sc.events <- ev{t: evEsc} // impatient second Esc while unwinding must not alter mode/close editor
		close(releaseCancel)

		pw.waitAfterContains(t, beforeCancel, "AXQL query canceled", 2*time.Second)

		// Stop event loop via EOF so we inspect live post-cancel editor state cleanly.
		p.sc.events <- ev{t: evEOF}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("event loop did not stop after cancel")
		}
		if p.axql.ed.text != sql || p.axql.ed.cursor != len(sql) {
			t.Fatalf("editor content/cursor lost on cancel: text=%q cursor=%d", p.axql.ed.text, p.axql.ed.cursor)
		}
		if p.axql.ed.mode != axqlModeInsert || !p.axql.open || !p.axql.focused {
			t.Fatalf("unexpected mode/focus after cancel: mode=%d open=%v focused=%v", p.axql.ed.mode, p.axql.open, p.axql.focused)
		}
		if p.axql.notice != "AXQL query canceled" || p.axql.errText != "" {
			t.Fatalf("unexpected notice/err after cancel: notice=%q err=%q", p.axql.notice, p.axql.errText)
		}
		// Non-TTY pipe measure() resets cols/rows from 100x30 to 80x24, proving acceptResize ran.
		if p.sc.cols != 80 || p.sc.rows != 24 {
			t.Fatalf("resize during busy did not update screen dimensions: got %dx%d", p.sc.cols, p.sc.rows)
		}
	})

	t.Run("visual_selection_preserved_on_esc_cancel", func(t *testing.T) {
		ctxCanceled := make(chan struct{})
		releaseCancel := make(chan struct{})
		p := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			<-ctx.Done()
			close(ctxCanceled)
			<-releaseCancel
			return service.AXQLResponse{}, ctx.Err()
		})
		p.axqlBusyDelay = 10 * time.Millisecond
		p.sc.events = make(chan ev, 16)
		pw := attachPipeWatcher(t, p)

		const script = "SELECT id FROM sessions;\nSELECT role, content FROM messages WHERE content LIKE %slow%;"
		secondStart := strings.Index(script, "SELECT role")
		openInlineAXQL(p, script)
		p.axql.ed.enterVisual()
		p.axql.ed.visualAnchor = secondStart
		p.axql.ed.cursor = len(script) - 1
		p.axql.ed.visualSelected = true
		wantSel, ok := p.axql.ed.selectedText()
		if !ok || !strings.Contains(wantSel, "FROM messages") {
			t.Fatalf("setup visual selection unexpected: ok=%v sel=%q", ok, wantSel)
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.runEventLoop(nil, func(Choice) error { return nil })
		}()

		p.sc.events <- ev{t: evShiftEnter}
		pw.waitContains(t, "Loading transcripts…", 2*time.Second)

		beforeCancel := pw.snapshotLen()
		p.sc.events <- ev{t: evEsc}
		select {
		case <-ctxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("evEsc did not cancel VISUAL transcript query")
		}
		p.sc.events <- ev{t: evEsc} // duplicate Esc while unwinding must NOT clear VISUAL selection
		close(releaseCancel)
		pw.waitAfterContains(t, beforeCancel, "AXQL query canceled", 2*time.Second)

		p.sc.events <- ev{t: evEOF}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("event loop did not stop")
		}
		if p.axql.ed.text != script {
			t.Fatalf("editor script altered: %q", p.axql.ed.text)
		}
		if p.axql.ed.mode != axqlModeVisual || !p.axql.ed.hasIntentionalSelection() {
			t.Fatalf("VISUAL selection lost after Esc cancel: mode=%d hasSel=%v", p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
		}
		gotSel, ok := p.axql.ed.selectedText()
		if !ok || gotSel != wantSel || p.axql.ed.visualAnchor != secondStart || p.axql.ed.cursor != len(script)-1 {
			t.Fatalf("VISUAL selection range changed: got=(%v, %q, anchor=%d, cursor=%d), want=(%q, anchor=%d, cursor=%d)",
				ok, gotSel, p.axql.ed.visualAnchor, p.axql.ed.cursor, wantSel, secondStart, len(script)-1)
		}
	})

	t.Run("results_next_page_refresh_and_apply_cancel_preserve_state", func(t *testing.T) {
		ctxCanceled := make(chan struct{}, 3)
		var page1Calls int
		p := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
			if req.Cursor == "" {
				page1Calls++
				if page1Calls == 1 {
					return service.AXQLResponse{
						Kind:        string(axql.StmtSelect),
						Entity:      axql.EntityMessages,
						Columns:     []string{"role", "content"},
						Rows:        [][]any{{"user", "page one hit"}},
						Keys:        []string{"m1"},
						SessionKeys: []string{"s1"},
						Total:       2,
						PageSize:    1,
						HasMore:     true,
						NextCursor:  "p2",
					}, nil
				}
			}
			<-ctx.Done()
			ctxCanceled <- struct{}{}
			return service.AXQLResponse{}, ctx.Err()
		})
		p.axqlBusyDelay = 10 * time.Millisecond
		p.sc.events = make(chan ev, 16)
		pw := attachPipeWatcher(t, p)

		const sql = "SELECT role, content FROM messages"
		openInlineAXQL(p, sql)
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = p.runEventLoop(nil, func(Choice) error { return nil })
		}()

		// Page 1 returns immediately.
		p.sc.events <- ev{t: evShiftEnter}
		pw.waitContains(t, "page one hit", 2*time.Second)

		// Cancel slow page 2 (]) via Esc -> stays on page 1 in Results.
		beforeNext := pw.snapshotLen()
		p.sc.events <- ev{t: evRune, r: ']'}
		pw.waitAfterContains(t, beforeNext, "Loading transcripts…", 2*time.Second)
		p.sc.events <- ev{t: evEsc}
		select {
		case <-ctxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("nextPage Esc did not cancel context")
		}
		pw.waitAfterContains(t, beforeNext, "AXQL query canceled", 2*time.Second)

		// Cancel slow refresh (r) via Esc -> keeps existing Results page intact.
		beforeRefresh := pw.snapshotLen()
		p.sc.events <- ev{t: evRune, r: 'r'}
		pw.waitAfterContains(t, beforeRefresh, "Loading transcripts…", 2*time.Second)
		p.sc.events <- ev{t: evEsc}
		select {
		case <-ctxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("refresh Esc did not cancel context")
		}
		pw.waitAfterContains(t, beforeRefresh, "AXQL query canceled", 2*time.Second)

		// Cancel slow multi-page apply (a) via Esc -> picker filter stays inactive.
		beforeApply := pw.snapshotLen()
		p.sc.events <- ev{t: evRune, r: 'a'}
		pw.waitAfterContains(t, beforeApply, "Loading transcripts…", 2*time.Second)
		p.sc.events <- ev{t: evEsc}
		select {
		case <-ctxCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("apply Esc did not cancel context")
		}
		pw.waitAfterContains(t, beforeApply, "AXQL query canceled", 2*time.Second)

		p.sc.events <- ev{t: evEOF}
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("event loop did not stop")
		}
		rs := p.axql.activeResult()
		if p.axql.focused || rs == nil || len(rs.pages) != 1 || rs.pageIdx != 0 {
			t.Fatalf("Results state damaged after cancel: focused=%v rs=%+v", p.axql.focused, rs)
		}
		if p.axqlFilter.active || p.axql.ed.text != sql {
			t.Fatalf("filter or draft damaged after apply cancel: active=%v text=%q", p.axqlFilter.active, p.axql.ed.text)
		}
	})

	t.Run("narrow_40x12_busy_frame_bounds", func(t *testing.T) {
		p := newIsolatedMessagePicker(t, sessions, nil)
		p.sc.cols, p.sc.rows = 40, 12
		openInlineAXQL(p, "SELECT content FROM messages")
		p.axql.busyLabel = "Loading transcripts…"
		p.axql.busyShown = true
		for _, focused := range []bool{true, false} {
			p.axql.focused = focused
			frame := p.frameLines()
			if len(frame) > 12 {
				t.Fatalf("focused=%v narrow busy frame height %d > 12", focused, len(frame))
			}
			for i, ln := range frame {
				if w := view.Width(ln); w > 40 {
					t.Fatalf("focused=%v narrow busy line %d width %d > 40: %q", focused, i, w, view.StripANSI(ln))
				}
			}
			stripped := view.StripANSI(strings.Join(frame, "\n"))
			if !strings.Contains(stripped, "Loading transcripts") || !strings.Contains(stripped, "Esc") {
				t.Fatalf("focused=%v narrow busy frame missing status or Esc hint:\n%s", focused, stripped)
			}
		}
	})
}

func TestAXQLFastQueryDoesNotConsumeQueuedKeysAndSlowTypeaheadPreserved(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}

	msgResp := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Columns:     []string{"role", "content"},
		Rows:        [][]any{{"user", "first hit"}, {"assistant", "second hit"}},
		Keys:        []string{"m1", "m2"},
		SessionKeys: []string{"s1", "s2"},
		Total:       2,
		PageSize:    25,
	}

	// 1. Fast query (< busyDelay) must NOT read p.sc.events, consume queued keys, or flicker busy status.
	pFast := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return msgResp, nil
	})
	pwFast := attachPipeWatcher(t, pFast)
	openInlineAXQL(pFast, "SELECT role, content FROM messages")
	pFast.sc.events = make(chan ev, 16)
	pFast.sc.events <- ev{t: evShiftEnter}
	pFast.sc.events <- ev{t: evRune, r: 'j'} // must stay queued for Results, NOT swallowed
	pFast.sc.events <- ev{t: evEnter}        // opens row 1 (s2)
	pFast.sc.events <- ev{t: evCtrlC}        // sentinel must remain unread in channel
	var fastChoice Choice
	if err := pFast.runEventLoop(nil, func(c Choice) error { fastChoice = c; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(fastChoice.Picked) != 1 || session.Key(fastChoice.Picked[0]) != "s2" {
		t.Fatalf("fast query queued keys were disrupted: picked=%+v", fastChoice.Picked)
	}
	if gotLen := len(pFast.sc.events); gotLen != 1 {
		t.Fatalf("fast query consumed sentinel event: remaining=%d, want 1", gotLen)
	}
	pwFast.mu.Lock()
	fastOut := view.StripANSI(pwFast.buf.String())
	pwFast.mu.Unlock()
	if strings.Contains(fastOut, "Loading transcripts") || strings.Contains(fastOut, "Running AXQL query") {
		t.Fatalf("fast query flickered busy status:\n%s", fastOut)
	}

	// 2. Fast query followed immediately by Esc in queue does NOT trigger busy cancel; Esc dismisses Results normally.
	pFastEsc := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return msgResp, nil
	})
	openInlineAXQL(pFastEsc, "SELECT role, content FROM messages")
	pFastEsc.sc.events = make(chan ev, 16)
	pFastEsc.sc.events <- ev{t: evShiftEnter} // runs fast -> enters Results
	pFastEsc.sc.events <- ev{t: evEsc}        // Results Esc -> dismisses results & closes editor
	pFastEsc.sc.events <- ev{t: evRune, r: 'q'}
	pFastEsc.sc.events <- ev{t: evCtrlC} // sentinel must remain unread
	var escChoice Choice
	if err := pFastEsc.runEventLoop(nil, func(c Choice) error { escChoice = c; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(escChoice.Picked) != 0 || pFastEsc.axql.open || pFastEsc.axqlResultsActive() {
		t.Fatalf("fast Esc sequence unexpectedly opened or kept AXQL open: picked=%+v open=%v active=%v", escChoice.Picked, pFastEsc.axql.open, pFastEsc.axqlResultsActive())
	}
	if gotLen := len(pFastEsc.sc.events); gotLen != 1 {
		t.Fatalf("fast Esc sequence consumed wrong number of events: remaining=%d, want 1", gotLen)
	}

	// 3. Slow query that succeeds preserves non-cancel typeahead keys in FIFO order.
	release := make(chan struct{})
	pSlow := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		select {
		case <-release:
			return msgResp, nil
		case <-ctx.Done():
			return service.AXQLResponse{}, ctx.Err()
		}
	})
	pSlow.axqlBusyDelay = 10 * time.Millisecond
	openInlineAXQL(pSlow, "SELECT role, content FROM messages")
	pSlow.sc.events = make(chan ev, 16)
	pwSlow := attachPipeWatcher(t, pSlow)

	done := make(chan Choice, 1)
	go func() {
		var chosen Choice
		_ = pSlow.runEventLoop(nil, func(c Choice) error { chosen = c; return nil })
		done <- chosen
	}()

	pSlow.sc.events <- ev{t: evShiftEnter}
	pwSlow.waitContains(t, "Loading transcripts…", 2*time.Second)
	// Typeahead arrives while busy frame is displayed.
	pSlow.sc.events <- ev{t: evRune, r: 'j'}
	pSlow.sc.events <- ev{t: evEnter}
	close(release)

	select {
	case chosen := <-done:
		if len(chosen.Picked) != 1 || session.Key(chosen.Picked[0]) != "s2" {
			t.Fatalf("slow query typeahead did not replay in order: picked=%+v", chosen.Picked)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow query with typeahead did not finish")
	}
}
