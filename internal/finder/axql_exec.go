package finder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

// axqlResultSet holds one executed statement's independent paging, cursor,
// cached page formatting, and UPDATE/CREATE confirmation state inside an
// ordered multi-statement run.
type axqlResultSet struct {
	stmtIndex      int
	stmtTotal      int
	stmt           axql.StatementSlice
	host           string
	pageSize       int
	sources        []string
	aggregated     bool
	transcript     bool
	isUpdate       bool
	isCreate       bool
	isDelete       bool
	named          *namedViewMeta
	pages          []service.AXQLResponse
	pageGroups     [][]pickerview.GroupTuple
	pageCache      []axqlFormattedPage
	formatRuns     int
	pageIdx        int
	rowCursor      int
	colCursor      int
	selection      axqlSelection
	rowTop         int
	tableLeft      int
	pendingToken   string
	appliedDone    bool
	partialApplied int
	partialFailed  []string
}

type axqlAsyncOp uint8

const (
	axqlOpNone axqlAsyncOp = iota
	axqlOpBatch
	axqlOpRefresh
	axqlOpNextPage
	axqlOpApplyCollect
	axqlOpYank
	axqlOpNamedView
)

type axqlExecMsg struct {
	gen         uint64
	op          axqlAsyncOp
	stmtIdx     int
	stmtTotal   int
	stmt        axql.StatementSlice
	resultIdx   int
	pageSize    int
	rs          axqlResultSet
	nextPage    service.AXQLResponse
	extraPages  []service.AXQLResponse
	appliedKeys []string
	yank        *axqlColumnYank
	totalRows   int
	err         error
	canceled    bool
}

// axqlWorkspace holds the unified inline AXQL editor, multi-statement result
// sets, and non-blocking async execution state inside picker.
type axqlWorkspace struct {
	nvim               *nvimWorksheet
	terminal           *worksheetTerminal
	returnEditor       string
	detail             axqlDetailCursor
	parked             *parkedAXQL
	native             *pickerFocus
	open               bool
	focused            bool
	initialized        bool
	ed                 axqlEditor
	savedName          string
	reviewLike         bool
	results            []axqlResultSet
	resultIdx          int
	queue              []axql.StatementSlice
	queueNext          int
	queueHost          string
	queueFreshBatch    bool
	queueBatchCtx      context.Context
	queueBatchCancel   context.CancelFunc
	inFlight           bool
	inFlightOp         axqlAsyncOp
	inFlightGen        uint64
	inFlightCancel     context.CancelFunc
	inFlightCanceling  bool
	busyLabel          string
	busyShown          bool
	busyTimer          *time.Timer
	pendingEvs         []ev
	errText            string
	errHint            string
	notice             string
	paste              []byte
	pasteOverflow      bool
	mutated            bool
	namedPlansReg      *pickerview.Registry
	namedPlans         map[string]*pickerview.CompiledPlan
	namedPlanCompiles  int
	namedViewPrefs     map[string]namedViewControls
	namedSnap          *pickerview.LiveSnapshot
	namedSnapFP        uint64
	namedSnapHost      string
	namedSnapMux       string
	namedSnapLocalOnly bool
}

func (w *axqlWorkspace) activeResult() *axqlResultSet {
	if len(w.results) == 0 || w.resultIdx < 0 || w.resultIdx >= len(w.results) {
		return nil
	}
	return &w.results[w.resultIdx]
}

func (w *axqlWorkspace) currentResp() (service.AXQLResponse, bool) {
	rs := w.activeResult()
	if rs == nil || len(rs.pages) == 0 || rs.pageIdx < 0 || rs.pageIdx >= len(rs.pages) {
		return service.AXQLResponse{}, false
	}
	return rs.pages[rs.pageIdx], true
}

func (w *axqlWorkspace) clearQueue() {
	if w.queueBatchCancel != nil {
		w.queueBatchCancel()
		w.queueBatchCancel = nil
	}
	w.queueBatchCtx = nil
	w.queue = nil
	w.queueNext = 0
	w.queueHost = ""
}

func (w *axqlWorkspace) hasQueuedStatements() bool {
	return w.queueNext < len(w.queue)
}

func (w *axqlWorkspace) remainingQueuedCount() int {
	return max(0, len(w.queue)-w.queueNext)
}

func (w *axqlWorkspace) clearResults() {
	w.detail = axqlDetailCursor{}
	w.results = nil
	w.resultIdx = 0
	w.clearQueue()
}

func (w *axqlWorkspace) invalidatePendingOnEdit() {
	for i := range w.results {
		w.results[i].pendingToken = ""
	}
	w.clearQueue()
}

func (w *axqlWorkspace) stopBusyTimer() {
	if w.busyTimer != nil {
		w.busyTimer.Stop()
	}
}

func (w *axqlWorkspace) busyTimerCh() <-chan time.Time {
	if w.inFlight && !w.busyShown && w.busyTimer != nil {
		return w.busyTimer.C
	}
	return nil
}

func (p *picker) axqlResultsActive() bool {
	return len(p.axql.results) > 0
}

func (p *picker) syncAXQLEditorModes() {
	if p.sc == nil {
		return
	}
	want := p.axql.open
	if p.sc.editorKeys == want && p.sc.paste == want {
		return
	}
	p.sc.setAXQLEditorModes(want)
}

func (p *picker) withSuspendedAXQLEditorModes(fn func()) {
	if p.sc != nil && p.sc.editorKeys {
		p.sc.setAXQLEditorModes(false)
		defer p.syncAXQLEditorModes()
	}
	fn()
}

func (p *picker) setAXQLFocus(focused bool) {
	if focused {
		p.clearAXQLSelection()
		if p.mode != mNormal {
			p.enter(mNormal)
		}
		p.locations.focused, p.locations.typing = false, false
		p.previewFocused = false
	}
	p.axql.focused = focused
	p.syncAXQLEditorModes()
}

func (p *picker) restoreNativePreviewAfterAXQL() {
	p.clearPreview()
	p.buildPreview()
}

func (p *picker) syncAXQLDraft() {
	p.syncAXQLDraftAt(0)
}

func (p *picker) syncAXQLDraftAt(editedAt int64) {
	if !p.axql.initialized || p.axql.nvim != nil {
		return
	}
	cursor := p.axql.ed.savedInsertCursor()
	if p.axql.ed.text != p.axqlLastQuery || p.axql.savedName != p.axqlLastSaved {
		if editedAt == 0 {
			editedAt = nextAXQLEditTime(p.axqlDraftEditedAt)
		}
		p.axqlDraftDirty, p.axqlDraftEditedAt = true, editedAt
	} else if p.axqlDraftBaseRev != 0 && cursor != p.axqlLastCursor {
		// Navigation is not a newer text edit and cannot win a write conflict.
		p.axqlDraftDirty = true
	}
	p.axqlLastQuery = p.axql.ed.text
	p.axqlLastCursor = cursor
	p.axqlLastCursorText = p.axql.ed.text
	p.axqlHasCursor = true
	p.axqlLastSaved = p.axql.savedName
}

func (p *picker) toggleAXQLEditor() {
	if !p.axqlResultsActive() {
		return
	}
	if p.axql.open {
		p.closeAXQLEditor()
	} else {
		p.openAXQLEditor(false)
	}
}

func (p *picker) openAXQLEditor(focus bool) bool {
	if p.sc == nil {
		p.notice = "AXQL query editor requires an interactive terminal"
		return false
	}
	if p.AXQL == nil {
		p.notice = "AXQL query service is unavailable"
		return false
	}
	p.stopHold()
	p.cancelMouse()
	p.enterAXQLMode()

	if !p.axql.open {
		p.ensureAXQLDraftLoaded()
		initial := p.axqlLastQuery
		saved := p.axqlLastSaved
		if p.axqlFilter.active {
			// Preserve a full multi-statement draft when present; only fall back
			// to the active filter SQL if there is no draft yet.
			if initial == "" {
				initial = p.axqlFilter.query
				p.axqlLastQuery = initial
			}
			if saved == "" {
				saved = p.axqlFilter.savedName
				p.axqlLastSaved = saved
			}
		}

		if !p.axql.initialized || p.axql.ed.text != initial || p.axql.savedName != saved {
			ed := newAXQLEditor(initial)
			if p.axqlHasCursor && p.axqlLastCursorText == ed.text {
				ed.cursor = clampByteCursor(ed.text, p.axqlLastCursor)
				ed.recomputeCompletions()
			} else if p.axqlFilter.active && p.axqlFilter.query != "" {
				if stmts, err := axql.SplitStatements(ed.text); err == nil {
					for _, st := range stmts {
						if st.Text == p.axqlFilter.query {
							ed.cursor = clampByteCursor(ed.text, st.Span.End)
							ed.recomputeCompletions()
							break
						}
					}
				}
			}
			p.axql.ed = ed
			p.axql.savedName = saved
			p.axql.initialized = true
		}
		if p.axqlFilter.active && p.axqlFilter.refreshErr != "" {
			p.axql.errText = "Last refresh failed: " + p.axqlFilter.refreshErr
		}
		if p.axql.reviewLike {
			if err := config.CheckStoredAXQL(p.axql.ed.text); err != nil {
				p.axql.notice = err.Error()
			}
		}
	}

	wasOpen := p.axql.open
	wasFocused := p.axql.open && p.axql.focused
	p.axql.open = true
	p.setAXQLFocus(focus)
	if focus && p.axql.nvim == nil {
		if !wasFocused {
			p.axql.ed.cursor = p.axql.ed.savedInsertCursor()
		}
		p.axql.ed.enterInsert()
	}
	p.syncAXQLDraft()
	if !wasOpen || focus && p.axql.returnEditor != "" {
		p.startNativeWorksheet()
	}
	if !wasOpen && p.axqlResultsActive() {
		p.syncAXQLPreview()
	}
	return true
}

func (p *picker) closeAXQLEditor() {
	if p.axql.inFlight {
		p.cancelAXQLInFlight()
	}
	wasOpen := p.axql.open
	p.stopNvim()
	p.syncAXQLDraft()
	p.persistAXQLDraft()
	p.axql.open = false
	p.axql.ed.inPaste = false
	p.axql.ed.lastCR = false
	p.axql.pasteOverflow = false
	p.setAXQLFocus(false)
	if wasOpen && p.axqlResultsActive() {
		p.syncAXQLPreview()
	} else if wasOpen {
		p.leaveAXQLMode()
	}
}

func (p *picker) dismissAXQLResults() {
	if p.axql.inFlight {
		p.cancelAXQLInFlight()
	}
	p.cancelMouse()
	p.lastClickKey = ""
	p.axql.parked = nil
	p.stopNvim()
	p.syncAXQLDraft()
	p.persistAXQLDraft()
	p.axql.clearResults()
	p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	p.axql.ed.errSpan = nil
	p.axql.open = false
	p.axql.ed.inPaste = false
	p.axql.ed.lastCR = false
	p.axql.pasteOverflow = false
	p.previewFocused = false
	p.setAXQLFocus(false)
	p.leaveAXQLMode()
}

func (p *picker) setAXQLError(err error) {
	p.setAXQLErrorAt(err, 0, "")
}

func (p *picker) setAXQLErrorAt(err error, baseOffset int, labelPrefix string) {
	if err == nil {
		p.axql.errText, p.axql.errHint, p.axql.ed.errSpan = "", "", nil
		return
	}
	p.axql.errHint = ""
	p.axql.ed.errSpan = nil
	if axErr, ok := axql.AsError(err); ok && len(axErr.Diagnostics) > 0 {
		d := axErr.Diagnostics[0]
		loc := ""
		if d.Span.Start >= 0 && (d.Span.Start > 0 || d.Span.End > 0 || baseOffset > 0) {
			start := clampByteCursor(p.axql.ed.text, baseOffset+d.Span.Start)
			end := clampByteCursor(p.axql.ed.text, baseOffset+d.Span.End)
			ln, col := byteOffsetLineCol(p.axql.ed.text, start)
			loc = fmt.Sprintf("L%d:%d ", ln, col)
			if end <= start && start < len(p.axql.ed.text) {
				_, sz := utf8.DecodeRuneInString(p.axql.ed.text[start:])
				end = start + sz
			}
			p.axql.ed.errSpan = &axql.Span{Start: start, End: end}
		}
		prefix := string(d.Kind)
		if d.Code != "" {
			prefix += " " + d.Code
		}
		p.axql.errText = sanitizeAXQLDisplay(fmt.Sprintf("%s%s%s: %s", labelPrefix, loc, prefix, d.Message))
		if d.Hint != "" {
			p.axql.errHint = sanitizeAXQLDisplay(d.Hint)
		}
		return
	}
	p.axql.errText = sanitizeAXQLDisplay(labelPrefix + err.Error())
}

func (p *picker) activeAXQLRunHost() string {
	if p.axqlFilter.active {
		return p.axqlFilter.host
	}
	return p.hostFilter
}

// planAXQLEditorRun resolves which statement(s) Shift+Enter or Ctrl-R should run:
//   - VISUAL with intentional selection: EXACT selected text split into 1..N
//     statements in document order (never broadening outside the selection).
//   - INSERT or NORMAL: complete statement at the cursor.
func (p *picker) planAXQLEditorRun() (stmts []axql.StatementSlice, fromSelection bool, err error) {
	if selText, lo, selected := p.worksheetSelection(); selected {
		if selText == "" {
			return nil, true, nil
		}
		parts, splitErr := axql.SplitStatements(selText)
		if splitErr != nil {
			return nil, true, shiftAXQLError(splitErr, lo)
		}
		for i := range parts {
			parts[i].Span.Start += lo
			parts[i].Span.End += lo
			parts[i].FullSpan.Start += lo
			parts[i].FullSpan.End += lo
		}
		return parts, true, nil
	}

	stmt, ok, splitErr := axql.StatementAt(p.axql.ed.text, p.axql.ed.cursor)
	if splitErr != nil {
		return nil, false, splitErr
	}
	if !ok {
		return nil, false, nil
	}
	return []axql.StatementSlice{stmt}, false, nil
}

func shiftAXQLError(err error, offset int) error {
	if offset <= 0 {
		return err
	}
	axErr, ok := axql.AsError(err)
	if !ok || len(axErr.Diagnostics) == 0 {
		return err
	}
	diags := slices.Clone(axErr.Diagnostics)
	for i := range diags {
		if diags[i].Span.Start >= 0 {
			diags[i].Span.Start += offset
			diags[i].Span.End += offset
		}
	}
	return &axql.Error{Diagnostics: diags}
}

func (p *picker) newAXQLActionContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	if p == nil || p.done == nil {
		return ctx, cancel
	}
	done := p.done
	stop := make(chan struct{})
	go func() {
		select {
		case <-done:
			cancel()
		case <-stop:
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() { close(stop) })
		cancel()
	}
}

func axqlBusyLabel(transcript bool, idx, total int) string {
	base := "Running AXQL query"
	if transcript {
		base = "Loading transcripts"
	}
	if total > 1 {
		return fmt.Sprintf("%s (%d/%d)…", base, idx+1, total)
	}
	return base + "…"
}

func (p *picker) cancelAXQLInFlight() {
	if !p.axql.inFlight {
		return
	}
	p.axql.inFlightCanceling = true
	p.axql.pendingEvs = p.axql.pendingEvs[:0]
	p.axql.busyLabel = "Canceling AXQL query…"
	if p.axql.inFlightCancel != nil {
		p.axql.inFlightCancel()
	}
}

func (p *picker) startAXQLAsync(op axqlAsyncOp, label string, parent context.Context, timeout time.Duration, work func(context.Context) axqlExecMsg) {
	if parent == nil {
		var cancel context.CancelFunc
		parent, cancel = p.newAXQLActionContext(timeout)
		if p.axqlExecReady == nil {
			defer cancel()
			msg := work(parent)
			msg.op = op
			p.handleAXQLExecMsg(msg)
			return
		}
		p.launchAXQLGoroutine(op, label, parent, cancel, work)
		return
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	if p.axqlExecReady == nil {
		defer cancel()
		msg := work(ctx)
		msg.op = op
		p.handleAXQLExecMsg(msg)
		return
	}
	p.launchAXQLGoroutine(op, label, ctx, cancel, work)
}

func (p *picker) launchAXQLGoroutine(op axqlAsyncOp, label string, ctx context.Context, cancel context.CancelFunc, work func(context.Context) axqlExecMsg) {
	p.stopHold()
	p.axql.inFlightGen++
	gen := p.axql.inFlightGen
	p.axql.inFlight = true
	p.axql.inFlightOp = op
	p.axql.inFlightCancel = cancel
	p.axql.inFlightCanceling = false
	p.axql.busyLabel = label
	p.axql.busyShown = op == axqlOpYank
	delay := p.axqlBusyDelayDur()
	if p.axql.busyTimer == nil {
		p.axql.busyTimer = time.NewTimer(delay)
	} else {
		if !p.axql.busyTimer.Stop() {
			select {
			case <-p.axql.busyTimer.C:
			default:
			}
		}
		p.axql.busyTimer.Reset(delay)
	}

	ready := p.axqlExecReady
	done := p.done
	go func() {
		defer cancel()
		msg := work(ctx)
		msg.gen = gen
		msg.op = op
		select {
		case ready <- msg:
		case <-done:
		}
	}()
}

// runAXQLQuery executes the active statement(s) according to editor mode and
// visual selection. Results render inline in the main picker grid while keeping
// the inline editor visible.
func (p *picker) runAXQLQuery() {
	if p.AXQL == nil {
		p.axql.errText = "AXQL query service is unavailable"
		return
	}
	if p.axql.reviewLike {
		if err := config.CheckStoredAXQL(p.axql.ed.text); err != nil {
			p.setAXQLError(err)
			p.setAXQLFocus(true)
			return
		}
	}
	plan, fromSelection, err := p.planAXQLEditorRun()
	if err != nil {
		p.setAXQLErrorAt(err, 0, "")
		p.setAXQLFocus(true)
		return
	}
	if len(plan) == 0 {
		switch {
		case fromSelection:
			p.axql.errText = "Selection contains no executable AXQL statement"
		case strings.TrimSpace(p.axql.ed.text) == "":
			p.axql.errText = "Enter an AXQL query (e.g. SELECT id, name, status FROM sessions)"
		default:
			p.axql.errText = "No AXQL statement at cursor — move onto a statement or select text"
		}
		p.axql.errHint = ""
		p.axql.ed.errSpan = nil
		p.setAXQLFocus(true)
		return
	}

	p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	p.axql.ed.errSpan = nil
	p.axql.clearResults()
	p.axql.queue = plan
	p.axql.queueNext = 0
	p.axql.queueHost = p.activeAXQLRunHost()
	p.syncAXQLDraft()
	p.persistAXQLDraft()

	p.runAXQLQueueUntilPauseOrDone(true)
}

func (p *picker) executeSingleAXQLStatement(ctx context.Context, stmt axql.StatementSlice, host string) (axqlResultSet, error) {
	if err := ctx.Err(); err != nil {
		return axqlResultSet{}, err
	}

	// Decide SELECT vs UPDATE vs CREATE in advance using the canonical shared
	// engine parser. Never retry a read-only denial with higher write permission.
	q, err := axql.ParseWithOptions(stmt.Text, axql.ParseOptions{Limits: p.axqlParseLimits()})
	if err != nil {
		return axqlResultSet{}, err
	}

	req := pickerAXQLRequest(stmt.Text, host)
	req.Confirm = ""

	var (
		resp     service.AXQLResponse
		isUpdate bool
		isCreate bool
		pageSize int
	)
	switch q.Kind() {
	case axql.StmtSelect:
		pageSize = p.axqlQueryPageSize()
		req.PageSize = pageSize
		resp, err = p.AXQL(ctx, req, false)
	case axql.StmtUpdate, axql.StmtDelete:
		isUpdate = true
		req.PageSize = 0 // Explicit write preview only (no confirmation token).
		resp, err = p.AXQL(ctx, req, true)
	case axql.StmtCreate:
		isUpdate = true
		isCreate = true
		req.PageSize = 0 // Explicit CREATE preview only (no confirmation token).
		resp, err = p.AXQL(ctx, req, true)
	default:
		return axqlResultSet{}, fmt.Errorf("unsupported AXQL statement kind %q", q.Kind())
	}
	if err != nil {
		return axqlResultSet{}, err
	}

	if err := validateAXQLGenericResult(q.Entity(), resp); err != nil {
		return axqlResultSet{}, err
	}
	rs := axqlResultSet{
		stmt:       stmt,
		host:       host,
		pageSize:   cmp.Or(resp.PageSize, pageSize),
		sources:    q.Sources(),
		aggregated: q.Kind() == axql.StmtSelect && (q.Aggregated() || resp.Aggregated),
		transcript: q.Kind() == axql.StmtSelect && q.RequiresTranscript(),
		isUpdate:   isUpdate || resp.Kind == string(axql.StmtUpdate) || resp.Kind == string(axql.StmtCreate) || resp.RequiresConfirm || resp.Preview != "",
		isCreate:   isCreate || resp.Kind == string(axql.StmtCreate),
		isDelete:   q.Kind() == axql.StmtDelete,
		pages:      []service.AXQLResponse{resp},
		pageIdx:    0,
	}
	if rs.isUpdate && resp.RequiresConfirm && resp.Confirm != "" {
		rs.pendingToken = resp.Confirm
	}
	return rs, nil
}

func (p *picker) runAXQLQueueUntilPauseOrDone(freshBatch bool) {
	if p.axql.queueBatchCancel != nil {
		p.axql.queueBatchCancel()
		p.axql.queueBatchCancel = nil
		p.axql.queueBatchCtx = nil
	}
	p.axql.queueFreshBatch = freshBatch
	if !p.axql.hasQueuedStatements() {
		p.finishAXQLBatchDone()
		return
	}
	batchTranscript := slices.ContainsFunc(p.axql.queue[p.axql.queueNext:], func(st axql.StatementSlice) bool {
		return p.axqlStatementRequiresTranscript(st.Text)
	})
	batchCtx, batchCancel := p.newAXQLActionContext(p.axqlBatchTimeoutFor(batchTranscript))
	p.axql.queueBatchCtx = batchCtx
	p.axql.queueBatchCancel = batchCancel
	p.stepAXQLQueue()
}

func (p *picker) stepAXQLQueue() {
	total := len(p.axql.queue)
	if p.axql.queueNext >= total {
		p.finishAXQLBatchDone()
		return
	}
	idx := p.axql.queueNext
	stmt := p.axql.queue[idx]
	host := p.axql.queueHost
	stmtTranscript := p.axqlStatementRequiresTranscript(stmt.Text)
	stmtTimeout := p.axqlStatementTimeoutDur(stmtTranscript)
	batchCtx := p.axql.queueBatchCtx
	if batchCtx == nil {
		batchCtx = context.Background()
	}

	p.startAXQLAsync(axqlOpBatch, axqlBusyLabel(stmtTranscript, idx, total), batchCtx, stmtTimeout, func(ctx context.Context) axqlExecMsg {
		rs, err := p.executeSingleAXQLStatement(ctx, stmt, host)
		return axqlExecMsg{
			stmtIdx:   idx,
			stmtTotal: total,
			stmt:      stmt,
			rs:        rs,
			err:       err,
		}
	})
}

func (p *picker) finishAXQLBatchDone() {
	p.axql.clearQueue()
	if len(p.axql.results) == 0 {
		p.setAXQLFocus(true)
		return
	}
	if p.axql.queueFreshBatch {
		// Present ordered multi-SELECT result sets starting at Result 1/N.
		p.axql.resultIdx = 0
	} else {
		// After confirming a paused write and finishing remaining statements,
		// land on the last newly produced result.
		p.axql.resultIdx = len(p.axql.results) - 1
	}
	p.setAXQLFocus(false)
	p.locations.focused = false
	p.previewFocused = false
	p.syncAXQLPreview()
}

func (p *picker) handleAXQLExecMsg(msg axqlExecMsg) {
	if p.axqlExecReady != nil {
		if !p.axql.inFlight || msg.gen != p.axql.inFlightGen {
			return
		}
		p.axql.stopBusyTimer()
		wasCanceled := p.axql.inFlightCanceling
		p.axql.inFlight = false
		p.axql.inFlightOp = axqlOpNone
		p.axql.inFlightCancel = nil
		p.axql.inFlightCanceling = false
		p.axql.busyLabel = ""
		p.axql.busyShown = false
		if wasCanceled {
			msg.canceled = true
			p.drainCancelEscapes(msg.op == axqlOpYank)
		}
	}

	if msg.op == axqlOpYank {
		// Copying an earlier SELECT must never advance or cancel a paused
		// write batch, including on Esc, timeout or a late page response.
		if msg.canceled {
			p.axql.notice = "Copy canceled"
		} else if msg.yank != nil && msg.yank.current(p) {
			if msg.err != nil {
				p.setAXQLErrorAt(msg.err, msg.stmt.Span.Start, "Copy failed: ")
			} else {
				p.copyAXQLText(msg.yank.text.String())
			}
		}
		return
	}
	if msg.canceled {
		p.axql.clearQueue()
		p.cancelMouse()
		p.lastClickKey = ""
		if msg.op == axqlOpNamedView {
			p.discardNamedViewTransitionInputs(true)
		} else {
			p.discardAXQLInputs(false, true)
		}
		p.axql.errText, p.axql.errHint, p.axql.ed.errSpan = "", "", nil
		p.axql.notice = "AXQL query canceled"
		if len(p.axql.results) > 0 {
			p.axql.resultIdx = len(p.axql.results) - 1
			p.syncAXQLPreview()
		}
		return
	}

	switch msg.op {
	case axqlOpBatch:
		if msg.err != nil {
			// Fail fast: stop remaining queued statements immediately.
			p.axql.clearQueue()
			label := ""
			if msg.stmtTotal > 1 {
				label = fmt.Sprintf("Statement %d/%d: ", msg.stmtIdx+1, msg.stmtTotal)
			}
			p.setAXQLErrorAt(msg.err, msg.stmt.Span.Start, label)
			if len(p.axql.results) > 0 {
				p.axql.resultIdx = len(p.axql.results) - 1
				p.syncAXQLPreview()
			}
			p.setAXQLFocus(true)
			return
		}
		rs := msg.rs
		rs.stmtIndex = msg.stmtIdx
		rs.stmtTotal = msg.stmtTotal
		p.axql.results = append(p.axql.results, rs)
		p.axql.queueNext++

		// Pause at every write preview (CREATE or UPDATE) that requires explicit
		// confirmation before running any subsequent statements in the queue.
		if rs.isUpdate && rs.pendingToken != "" {
			if p.axql.queueBatchCancel != nil {
				p.axql.queueBatchCancel()
				p.axql.queueBatchCancel = nil
				p.axql.queueBatchCtx = nil
			}
			p.axql.resultIdx = len(p.axql.results) - 1
			p.setAXQLFocus(false)
			p.locations.focused = false
			p.previewFocused = false
			if rem := p.axql.remainingQueuedCount(); rem > 0 {
				verb := "UPDATE"
				if rs.isCreate {
					verb = "CREATE"
				} else if rs.isDelete {
					verb = "DELETE"
				}
				p.axql.notice = axqlWritePrefix(rs.pages[0].Host) + fmt.Sprintf("Confirm %s %d/%d with y (%d queued after confirm)", verb, msg.stmtIdx+1, msg.stmtTotal, rem)
			}
			p.syncAXQLPreview()
			return
		}
		p.stepAXQLQueue()

	case axqlOpRefresh:
		if msg.err != nil {
			p.setAXQLErrorAt(msg.err, msg.stmt.Span.Start, "")
			return
		}
		if msg.resultIdx >= 0 && msg.resultIdx < len(p.axql.results) {
			old := p.axql.results[msg.resultIdx]
			refreshed := msg.rs
			refreshed.stmtIndex = old.stmtIndex
			refreshed.stmtTotal = old.stmtTotal
			p.axql.results[msg.resultIdx] = refreshed
			p.syncAXQLPreview()
		}

	case axqlOpNextPage:
		if msg.err != nil {
			p.setAXQLErrorAt(msg.err, msg.stmt.Span.Start, "")
			return
		}
		rs := p.axql.activeResult()
		if rs == nil || msg.resultIdx != p.axql.resultIdx || len(rs.pages) == 0 {
			return
		}
		seenCursors := make(map[string]bool, len(rs.pages))
		seenKeys := make(map[string]bool)
		receivedBefore := 0
		for _, pg := range rs.pages {
			if pg.NextCursor != "" {
				seenCursors[pg.NextCursor] = true
			}
			receivedBefore += len(pg.Rows)
			for _, k := range pg.Keys {
				if validAXQLKey(k) {
					seenKeys[k] = true
				}
			}
		}
		if err := validateAXQLSelectPage(rs.pages[0], msg.nextPage, false, rs.aggregated, receivedBefore, seenKeys); err != nil {
			p.setAXQLErrorAt(err, rs.stmt.Span.Start, "")
			if errors.Is(err, service.ErrAXQLStaleCursor) {
				p.axql.notice = "Results are stale — press r to refresh"
			}
			return
		}
		if msg.nextPage.NextCursor != "" && seenCursors[msg.nextPage.NextCursor] {
			p.setAXQLErrorAt(errors.New("AXQL paging cursor repeated; press r to refresh"), rs.stmt.Span.Start, "")
			return
		}
		rs.pageSize = cmp.Or(rs.pageSize, msg.nextPage.PageSize, msg.pageSize)
		rs.pages = append(rs.pages, msg.nextPage)
		p.clearAXQLSelection()
		rs.pageIdx = len(rs.pages) - 1
		rs.rowCursor, rs.rowTop = 0, 0
		p.axql.notice, p.axql.errText = "", ""
		p.syncAXQLPreview()

	case axqlOpNamedView:
		p.applyNamedViewExecMsg(msg)

	case axqlOpApplyCollect:
		if msg.err != nil {
			p.setAXQLErrorAt(msg.err, msg.stmt.Span.Start, "")
			if errors.Is(msg.err, service.ErrAXQLStaleCursor) {
				p.axql.notice = "Results are stale — press r to refresh before applying"
			}
			return
		}
		rs := p.axql.activeResult()
		if rs == nil || msg.resultIdx != p.axql.resultIdx || len(rs.pages) == 0 {
			return
		}
		first := rs.pages[0]
		if first.Total > 0 && msg.totalRows != first.Total {
			p.setAXQLErrorAt(fmt.Errorf("incomplete AXQL result: received %d of %d rows; press r to refresh", msg.totalRows, first.Total), rs.stmt.Span.Start, "")
			return
		}
		if len(msg.extraPages) > 0 {
			rs.pages = append(rs.pages, msg.extraPages...)
		}
		if !p.finishApplyAXQLFilter(rs, msg.appliedKeys) {
			p.discardAXQLInputs(false, true)
		}
	}
}

// Before the busy indicator, typeahead stays in sc.events; afterwards it
// can be split across pendingEvs and sc.events. Only a transition to another
// result grid may keep a deliberate editor switch and subsequent typing.
func (p *picker) discardAXQLInputs(drainScreen, keepTyping bool) {
	if p.axql.open && p.axql.focused {
		return
	}
	queued := p.axql.pendingEvs
	p.axql.pendingEvs = queued[:0]
	typing := false
	filter := func(e ev) (stop bool) {
		if e.t == evEOF || e.t == evCtrlC {
			p.axql.pendingEvs = append(p.axql.pendingEvs[:0], e)
			return true
		}
		if p.sc != nil && p.sc.acceptResize(e) {
			return false
		}
		if !keepTyping {
			// A paste may straddle the first native frame. Its remaining
			// bytes still belong to the results grid, not native actions.
			switch e.t {
			case evPasteStart:
				p.inNonEditorPaste = true
			case evPasteEnd:
				p.inNonEditorPaste = false
			}
		} else if typing || p.isTypedInputModeSwitch(e) {
			typing = true
			p.axql.pendingEvs = append(p.axql.pendingEvs, e)
		}
		return false
	}
	for _, e := range queued {
		if filter(e) {
			return
		}
	}
	if !drainScreen || p.sc == nil {
		return
	}
	for {
		select {
		case e, ok := <-p.sc.events:
			if !ok {
				e = ev{t: evEOF}
			}
			if filter(e) {
				return
			}
		default:
			return
		}
	}
}

// drainCancelEscapes absorbs duplicate Esc events queued while an async query
// was unwinding so an impatient double-Esc does not clear VISUAL selection or
// close the workspace.
func (p *picker) drainCancelEscapes(yank bool) {
	if p.sc == nil || p.sc.events == nil {
		return
	}
	for {
		select {
		case e, ok := <-p.sc.events:
			if !ok || e.t == evEOF {
				p.axql.pendingEvs = append(p.axql.pendingEvs[:0], ev{t: evEOF})
				return
			}
			if p.sc.acceptResize(e) || yank && p.consumeAXQLResultPaste(e) {
				continue
			}
			switch e.t {
			case evEsc, evHold, evMouse:
			case evCtrlC:
				p.axql.pendingEvs = append(p.axql.pendingEvs[:0], ev{t: evCtrlC})
				return
			default:
				p.axql.pendingEvs = append(p.axql.pendingEvs, e)
			}
		default:
			return
		}
	}
}

// refreshActiveAXQLResult re-executes ONLY the currently viewed result set so
// earlier writes in a multi-statement run are never replayed.
func (p *picker) refreshActiveAXQLResult() {
	rs := p.axql.activeResult()
	if rs == nil {
		p.runAXQLQuery()
		return
	}
	if rs.named != nil {
		p.refreshNamedView(rs)
		return
	}
	p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	p.axql.ed.errSpan = nil

	transcript := rs.transcript || p.axqlStatementRequiresTranscript(rs.stmt.Text)
	stmt := rs.stmt
	host := rs.host
	resIdx := p.axql.resultIdx
	p.startAXQLAsync(axqlOpRefresh, axqlBusyLabel(transcript, 0, 1), nil, p.axqlStatementTimeoutDur(transcript), func(ctx context.Context) axqlExecMsg {
		refreshed, err := p.executeSingleAXQLStatement(ctx, stmt, host)
		return axqlExecMsg{
			stmt:      stmt,
			resultIdx: resIdx,
			rs:        refreshed,
			err:       err,
		}
	})
}

func (p *picker) nextAXQLResult() {
	if len(p.axql.results) <= 1 {
		return
	}
	if p.axql.resultIdx+1 >= len(p.axql.results) {
		p.axql.notice = fmt.Sprintf("Already on result %d of %d", len(p.axql.results), len(p.axql.results))
		return
	}
	p.clearAXQLSelection()
	p.axql.resultIdx++
	p.axql.notice, p.axql.errText, p.axql.errHint = "", "", ""
	p.syncAXQLPreview()
}

func (p *picker) prevAXQLResult() {
	if len(p.axql.results) <= 1 {
		return
	}
	if p.axql.resultIdx <= 0 {
		p.axql.notice = "Already on result 1"
		return
	}
	p.clearAXQLSelection()
	p.axql.resultIdx--
	p.axql.notice, p.axql.errText, p.axql.errHint = "", "", ""
	p.syncAXQLPreview()
}

func (p *picker) nextAXQLPage() {
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || rs.isUpdate {
		return
	}
	if rs.pageIdx+1 < len(rs.pages) {
		p.clearAXQLSelection()
		rs.pageIdx++
		rs.rowCursor, rs.rowTop = 0, 0
		p.axql.notice, p.axql.errText = "", ""
		p.syncAXQLPreview()
		return
	}
	if resp.NextCursor == "" {
		p.axql.notice = "Already on the last page"
		return
	}
	if !resp.HasMore {
		p.setAXQLErrorAt(errors.New("inconsistent AXQL page: cursor returned without has_more; press r to refresh"), rs.stmt.Span.Start, "")
		return
	}
	seenCursors := make(map[string]bool, len(rs.pages))
	for i, pg := range rs.pages {
		if i < len(rs.pages)-1 && pg.NextCursor != "" {
			seenCursors[pg.NextCursor] = true
		}
	}
	if seenCursors[resp.NextCursor] {
		p.setAXQLErrorAt(errors.New("AXQL paging cursor repeated; press r to refresh"), rs.stmt.Span.Start, "")
		return
	}
	transcript := rs.transcript || p.axqlStatementRequiresTranscript(rs.stmt.Text)
	pageSize := cmp.Or(rs.pageSize, resp.PageSize, p.axqlQueryPageSize())
	req := pickerAXQLRequest(rs.stmt.Text, rs.host)
	req.PageSize, req.Cursor = pageSize, resp.NextCursor
	stmt := rs.stmt
	resIdx := p.axql.resultIdx
	axqlFn := p.AXQL
	p.startAXQLAsync(axqlOpNextPage, axqlBusyLabel(transcript, 0, 1), nil, p.axqlStatementTimeoutDur(transcript), func(ctx context.Context) axqlExecMsg {
		nextResp, err := axqlFn(ctx, req, false)
		return axqlExecMsg{
			stmt:      stmt,
			resultIdx: resIdx,
			pageSize:  pageSize,
			nextPage:  nextResp,
			err:       err,
		}
	})
}

func (p *picker) prevAXQLPage() {
	rs := p.axql.activeResult()
	if rs == nil || rs.isUpdate || rs.pageIdx <= 0 {
		if rs != nil && !rs.isUpdate && len(rs.pages) > 0 {
			p.axql.notice = "Already on page 1"
		}
		return
	}
	p.clearAXQLSelection()
	rs.pageIdx--
	rs.rowCursor, rs.rowTop = 0, 0
	p.axql.notice, p.axql.errText = "", ""
	p.syncAXQLPreview()
}

func (p *picker) openSessionByExactAXQLKey(key string) bool {
	sess, reason := p.exactSessionForAXQLKey(key)
	// The inline results snapshot can outlive the picker's inventory. Reconcile
	// once with the exact key, never a fuzzy match or a different host's Session.
	if reason != "" && key != "" && p.refreshAXQLInventory(strings.Contains(key, "/")) {
		sess, reason = p.exactSessionForAXQLKey(key)
	}
	if reason != "" {
		p.axql.errText = sanitizeAXQLDisplay(reason)
		p.axql.errHint = ""
		p.axql.ed.errSpan = nil
		return false
	}
	wasOpen := p.axql.open
	if wasOpen && p.sc != nil {
		p.sc.setAXQLEditorModes(false)
	}
	ok, msg := p.openPickedSessions([]session.Session{sess}, false)
	if !ok {
		if wasOpen {
			p.syncAXQLEditorModes()
		}
		if msg != "" {
			p.axql.errText = sanitizeAXQLDisplay(msg)
			p.axql.errHint = ""
			p.axql.ed.errSpan = nil
		}
		return false
	}
	p.axql.errText, p.axql.errHint, p.axql.notice = "", "", ""
	p.syncAXQLDraft()
	p.persistAXQLDraft()
	return true
}

func (p *picker) canApplyAXQLFilter(resp service.AXQLResponse) bool {
	rs := p.axql.activeResult()
	if rs == nil || len(rs.pages) == 0 || rs.isUpdate || (len(rs.sources) > 0 && rs.sources[0] != resp.Entity) {
		return false
	}
	if rs.named != nil && (rs.named.usesPanes || axql.HasSessionOwner(resp.Entity) && (rs.named.hasWhereRefinements || rs.named.muxFilter != "")) {
		return false
	}
	_, err := queryRowKeys(rs.pages[0], resp, rs.aggregated)
	return err == nil
}

func (p *picker) canOpenSelectedAXQLSession(resp service.AXQLResponse) bool {
	rs := p.axql.activeResult()
	if rs == nil || rs.isUpdate || axqlResponseIsAggregated(resp, rs) || !axql.HasSessionOwner(resp.Entity) {
		return false
	}
	if _, err := axqlRowSessionKeys(resp, rs.aggregated); err != nil {
		return false
	}
	return len(resp.Rows) > 0 && rs.rowCursor >= 0 && rs.rowCursor < len(resp.Rows)
}

func (p *picker) openSelectedAXQLSession() bool {
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || rs.isUpdate || axqlResponseIsAggregated(resp, rs) || !axql.HasSessionOwner(resp.Entity) {
		return false
	}
	if len(resp.Rows) == 0 {
		p.axql.notice = "No row selected"
		return false
	}
	if rs.rowCursor < 0 || rs.rowCursor >= len(resp.Rows) {
		p.axql.errText = "Selected row is out of range — press r to refresh"
		p.axql.errHint = ""
		p.axql.ed.errSpan = nil
		return false
	}
	if len(resp.SessionKeys) != len(resp.Rows) {
		p.axql.errText = "Incomplete result: missing Session keys — press r to refresh"
		p.axql.errHint = ""
		p.axql.ed.errSpan = nil
		return false
	}
	key := resp.SessionKeys[rs.rowCursor]
	if !validAXQLKey(key) {
		p.axql.errText = "Selected row has no valid Session key — press r to refresh"
		p.axql.errHint = ""
		p.axql.ed.errSpan = nil
		return false
	}
	for _, sk := range resp.SessionKeys {
		if !validAXQLKey(sk) {
			p.axql.errText = "Incomplete result: malformed Session keys — press r to refresh"
			p.axql.errHint = ""
			p.axql.ed.errSpan = nil
			return false
		}
	}
	return p.openSessionByExactAXQLKey(key)
}

func (p *picker) finishApplyAXQLFilter(rs *axqlResultSet, ordered []string) bool {
	if axql.HasSessionOwner(rs.pages[0].Entity) {
		for _, count := range p.sessionOwnerCounts(rs.host, ordered) {
			if count != 1 {
				p.setAXQLError(errors.New("Session identity is stale or ambiguous; refresh before applying"))
				return false
			}
		}
		saved := p.axql.savedName
		if rs.named != nil {
			saved = rs.named.label
		}
		p.toggleAXQLMode()
		p.applyAXQLFilter(rs.stmt.Text, saved, rs.host, ordered)
	} else if err := p.applyEntityQuery(rs, ordered); err != nil {
		p.setAXQLError(err)
		return false
	}
	p.discardAXQLInputs(true, false)
	return true
}

func (p *picker) applyAXQLFilterFromResults() bool {
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || rs.isUpdate || p.axql.inFlight || p.axql.focused {
		p.axql.notice = "Focus a SELECT result to apply it to AX"
		return false
	}
	if resp.Entity == "query" {
		p.axql.notice = "SQL result has no verified AX identities; inspect rows only"
		return false
	}
	if axqlResponseIsAggregated(resp, rs) {
		p.axql.notice = "Grouped or aggregate AXQL results cannot filter AX"
		return false
	}
	if len(rs.sources) > 0 && rs.sources[0] != resp.Entity {
		p.axql.notice = "Result entity does not match the query"
		return false
	}
	if rs.named != nil && rs.named.usesPanes {
		p.axql.notice = "Views referencing picker-local panes cannot be applied as a live Sessions filter — press Enter to open"
		return false
	}
	if rs.named != nil && axql.HasSessionOwner(resp.Entity) && rs.named.muxFilter != "" {
		p.axql.notice = "Clear the Client filter before applying as a live Sessions filter, or press Enter to open"
		return false
	}
	if rs.named != nil && axql.HasSessionOwner(resp.Entity) && rs.named.hasWhereRefinements {
		p.axql.notice = "Clear active view filters/state (c or f) before applying as a live Sessions filter, or press Enter to open"
		return false
	}
	return p.collectAXQLPages(rs, nil)
}

// Apply collects verified AX identities; column yank streams only the selected
// fields. Both must follow the same validated snapshot and cursor chain.
func (p *picker) collectAXQLPages(rs *axqlResultSet, yank *axqlColumnYank) bool {
	seen := make(map[string]bool)
	seenKeys := make(map[string]bool)
	seenCursors := make(map[string]bool)
	var ordered []string
	totalRows := 0
	first := rs.pages[0]
	maxRows := p.axqlMaxResultRows()
	aggregated := rs.aggregated

	consumePage := func(pg service.AXQLResponse, isFirst bool) error {
		if err := validateAXQLSelectPage(first, pg, isFirst, aggregated, totalRows, seenKeys); err != nil {
			return err
		}
		if pg.Total > maxRows || totalRows+len(pg.Rows) > maxRows {
			return fmt.Errorf("query matched %d rows, exceeding active max_result_rows limit of %d; narrow the WHERE clause or add LIMIT", max(pg.Total, totalRows+len(pg.Rows)), maxRows)
		}
		if yank != nil {
			if pg.Kind != string(axql.StmtSelect) || pg.RequiresConfirm || pg.Confirm != "" || pg.Action != "" || pg.Preview != "" || pg.Applied != 0 || pg.HasMore && pg.SnapshotAt.IsZero() {
				return errors.New("cannot verify AXQL SELECT snapshot; press r to refresh")
			}
			if err := yank.addRows(pg.Rows, totalRows != 0); err != nil {
				return err
			}
			totalRows += len(pg.Rows)
			return nil
		}
		rowKeys, keyErr := queryRowKeys(first, pg, aggregated)
		if keyErr != nil {
			return fmt.Errorf("%v; press r to refresh", keyErr)
		}
		for _, k := range rowKeys {
			if !seen[k] {
				seen[k] = true
				ordered = append(ordered, k)
			}
		}
		totalRows += len(pg.Rows)
		return nil
	}

	// Never substitute a fresh page-one query for the displayed snapshot.
	for i, pg := range rs.pages {
		if i > 0 && rs.pages[i-1].NextCursor == "" {
			p.setAXQLError(errors.New("disconnected AXQL pages; press r to refresh"))
			return false
		}
		if err := consumePage(pg, i == 0); err != nil {
			if yank != nil {
				p.setAXQLErrorAt(err, rs.stmt.Span.Start, "Copy failed: ")
			} else {
				p.setAXQLErrorAt(err, rs.stmt.Span.Start, "")
				if errors.Is(err, service.ErrAXQLStaleCursor) {
					p.axql.notice = "Results are stale — press r to refresh before applying"
				}
			}
			return false
		}
		if pg.NextCursor != "" {
			if seenCursors[pg.NextCursor] {
				p.setAXQLErrorAt(errors.New("AXQL paging cursor repeated; press r to refresh"), rs.stmt.Span.Start, "")
				return false
			}
			seenCursors[pg.NextCursor] = true
		}
	}

	last := rs.pages[len(rs.pages)-1]
	if last.NextCursor == "" {
		if first.Total > 0 && totalRows != first.Total {
			p.setAXQLErrorAt(fmt.Errorf("incomplete AXQL result: received %d of %d rows; press r to refresh", totalRows, first.Total), rs.stmt.Span.Start, "")
			return false
		}
		if yank != nil {
			p.copyAXQLText(yank.text.String())
			return false
		}
		return p.finishApplyAXQLFilter(rs, ordered)
	}

	transcript := rs.transcript || p.axqlStatementRequiresTranscript(rs.stmt.Text)
	pageSize := cmp.Or(rs.pageSize, last.PageSize, p.axqlQueryPageSize())
	maxExtra := axqlMaxCollectPagesFor(maxRows, pageSize)
	stmt := rs.stmt
	stmtHost := rs.host
	resIdx := p.axql.resultIdx
	axqlFn := p.AXQL
	cursor := last.NextCursor

	op, label := axqlOpApplyCollect, axqlBusyLabel(transcript, 0, 1)
	if yank != nil {
		op, label = axqlOpYank, "Copying all rows…"
	}
	p.startAXQLAsync(op, label, nil, p.axqlBatchTimeoutFor(transcript), func(ctx context.Context) (msg axqlExecMsg) {
		defer func() {
			msg.yank = yank
			if yank != nil && msg.err == nil {
				msg.err = ctx.Err()
			}
		}()
		var extraPages []service.AXQLResponse
		for range maxExtra {
			if err := ctx.Err(); err != nil {
				return axqlExecMsg{stmt: stmt, resultIdx: resIdx, err: err}
			}
			req := pickerAXQLRequest(stmt.Text, stmtHost)
			req.PageSize = pageSize
			req.Cursor = cursor
			nextResp, err := axqlFn(ctx, req, false)
			if err != nil {
				return axqlExecMsg{stmt: stmt, resultIdx: resIdx, err: err}
			}
			if err := consumePage(nextResp, false); err != nil {
				return axqlExecMsg{stmt: stmt, resultIdx: resIdx, err: err}
			}
			if yank == nil {
				extraPages = append(extraPages, nextResp)
			}
			if nextResp.NextCursor == "" {
				return axqlExecMsg{
					stmt:        stmt,
					resultIdx:   resIdx,
					extraPages:  extraPages,
					appliedKeys: ordered,
					totalRows:   totalRows,
				}
			}
			if seenCursors[nextResp.NextCursor] {
				return axqlExecMsg{stmt: stmt, resultIdx: resIdx, err: errors.New("AXQL paging cursor repeated; press r to refresh")}
			}
			seenCursors[nextResp.NextCursor] = true
			cursor = nextResp.NextCursor
		}
		return axqlExecMsg{
			stmt:      stmt,
			resultIdx: resIdx,
			err:       fmt.Errorf("AXQL result exceeded collection limit (%d pages); narrow WHERE clause", maxExtra),
		}
	})
	return !p.inAXQL()
}

func (p *picker) confirmAXQLUpdate() {
	if p.axql.nvim != nil {
		if _, ok := p.nvimSnapshot(); !ok {
			return
		}
	}
	rs := p.axql.activeResult()
	resp, ok := p.axql.currentResp()
	if !ok || rs == nil || !rs.isUpdate {
		return
	}
	isCreate := rs.isCreate || resp.Kind == string(axql.StmtCreate) || resp.Action == "create"
	isPlace := !isCreate && resp.Action == "place"
	isMetadata := !isCreate && !isPlace && resp.Action == "metadata"
	stmtLabel := "UPDATE"
	if isCreate {
		stmtLabel = "CREATE"
	} else if rs.isDelete {
		stmtLabel = "DELETE"
	}
	if rs.pendingToken == "" || !resp.RequiresConfirm {
		p.axql.notice = fmt.Sprintf("No pending %s changes to confirm", stmtLabel)
		return
	}

	var msg string
	switch {
	case rs.isDelete:
		msg = fmt.Sprintf("Confirm AXQL DELETE: remove %d local AX records from %s? [%s]", resp.Total, sanitizeAXQLDisplay(resp.Entity), formatKeySample(resp.Keys, 3))
	case isCreate:
		dest := sanitizeAXQLDisplay(resp.Destination)
		location, muxLabel := axqlCreateLabels(resp.Host, resp.DestinationMux)
		position := ""
		if rs.stmtTotal > 1 {
			position = fmt.Sprintf(" (%d/%d)", rs.stmtIndex+1, rs.stmtTotal)
		}
		msg = fmt.Sprintf("Confirm AXQL CREATE%s: create %s %q (Client: %s)?", position, location, dest, muxLabel)
	case isPlace:
		toApply := max(0, resp.Total-resp.AlreadyPlaced)
		if toApply == 0 {
			toApply = len(resp.Keys)
		}
		dest := sanitizeAXQLDisplay(resp.Destination)
		var details []string
		if resp.WillResume > 0 {
			details = append(details, fmt.Sprintf("%d resume", resp.WillResume))
		}
		if resp.WillUnarchive > 0 {
			details = append(details, fmt.Sprintf("%d unarchive", resp.WillUnarchive))
		}
		if resp.WillMove > 0 {
			details = append(details, fmt.Sprintf("%d move", resp.WillMove))
		}
		if resp.WillPrefer > 0 {
			details = append(details, fmt.Sprintf("%d prefer location", resp.WillPrefer))
		}
		detailSuffix := ""
		if len(details) > 0 {
			detailSuffix = " (" + strings.Join(details, ", ") + ")"
		}
		if rs.stmtTotal > 1 {
			msg = fmt.Sprintf("Confirm AXQL UPDATE (%d/%d): place %d session%s in %q%s?", rs.stmtIndex+1, rs.stmtTotal, toApply, plural(toApply), dest, detailSuffix)
		} else {
			msg = fmt.Sprintf("Confirm AXQL UPDATE: place %d session%s in %q%s?", toApply, plural(toApply), dest, detailSuffix)
		}
		if sample := formatKeySample(resp.Keys, 3); sample != "" {
			msg += " [" + sample + "]"
		}
	case isMetadata:
		toApply := max(0, resp.Total-resp.Unchanged)
		if toApply == 0 {
			toApply = len(resp.Keys)
		}
		unchangedSuffix := ""
		if resp.Unchanged > 0 {
			unchangedSuffix = fmt.Sprintf(" (%d unchanged)", resp.Unchanged)
		}
		if rs.stmtTotal > 1 {
			msg = fmt.Sprintf("Confirm AXQL UPDATE (%d/%d): update metadata on %d session%s%s?", rs.stmtIndex+1, rs.stmtTotal, toApply, plural(toApply), unchangedSuffix)
		} else {
			msg = fmt.Sprintf("Confirm AXQL UPDATE: update metadata on %d session%s%s?", toApply, plural(toApply), unchangedSuffix)
		}
		if sample := formatKeySample(resp.Keys, 3); sample != "" {
			msg += " [" + sample + "]"
		}
	default:
		action := cmp.Or(sanitizeAXQLDisplay(resp.Action), "archive")
		toApply := max(0, resp.Total-resp.AlreadyArchived)
		if toApply == 0 {
			toApply = len(resp.Keys)
		}
		sample := formatKeySample(resp.Keys, 3)
		msg = fmt.Sprintf("Confirm AXQL UPDATE: %s %d stopped session%s?", action, toApply, plural(toApply))
		if rs.stmtTotal > 1 {
			msg = fmt.Sprintf("Confirm AXQL UPDATE (%d/%d): %s %d stopped session%s?", rs.stmtIndex+1, rs.stmtTotal, action, toApply, plural(toApply))
		}
		if sample != "" {
			msg += " [" + sample + "]"
		}
	}

	if !p.askConfirm(axqlWritePrefix(resp.Host) + msg) {
		hadQueued := p.axql.hasQueuedStatements()
		p.axql.clearQueue()
		switch {
		case hadQueued:
			p.axql.notice = fmt.Sprintf("%s cancelled — remaining queued statements stopped", stmtLabel)
		case rs.isDelete:
			p.axql.notice = "DELETE cancelled — no AX records were removed"
		case isCreate:
			p.axql.notice = "CREATE cancelled — no location was created"
		default:
			p.axql.notice = "UPDATE cancelled — no sessions were modified"
		}
		return
	}

	// The modal blocks picker updates, not plugin callbacks. Recheck the
	// worksheet after consent, including edits that were subsequently undone.
	if p.axql.nvim != nil {
		if _, ok := p.nvimSnapshot(); !ok || rs.pendingToken == "" {
			p.axql.invalidatePendingOnEdit()
			p.axql.notice = "Confirmation canceled · run the statement again to preview"
			return
		}
	}

	// Single-use confirmation token: consume locally before sending so a retry
	// always requires a fresh preview.
	token := rs.pendingToken
	rs.pendingToken = ""

	timeout := p.axqlQueryTimeoutDur()
	if isPlace {
		timeout = p.axqlConfirmTimeoutDur()
	}
	ctx, cancel := p.newAXQLActionContext(timeout)
	defer cancel()
	req := pickerAXQLRequest(rs.stmt.Text, rs.host)
	req.Confirm = token
	appliedResp, err := p.AXQL(ctx, req, true)
	if err != nil {
		// Error stops any remaining queued statements without replaying earlier writes.
		hadQueued := p.axql.hasQueuedStatements()
		p.axql.clearQueue()

		partialApplied := appliedResp.Applied
		var partialFailed []string
		if ae, ok := service.AsAXQLError(err); ok {
			if ae.Applied > partialApplied {
				partialApplied = ae.Applied
			}
			partialFailed = ae.Failed
		}

		p.setAXQLErrorAt(err, rs.stmt.Span.Start, "")
		if partialApplied > 0 {
			p.axql.mutated = true
			rs.partialApplied = partialApplied
			rs.partialFailed = slices.Clone(partialFailed)
			rs.appliedDone = false
			if appliedResp.Applied > 0 && len(appliedResp.Columns) > 0 {
				rs.pages = []service.AXQLResponse{appliedResp}
				rs.pageCache = nil
				rs.pageIdx = 0
				rs.rowCursor, rs.rowTop = 0, 0
			}
			pastVerb := "archived"
			switch {
			case isPlace:
				pastVerb = "placed"
			case isMetadata:
				pastVerb = "updated"
			}
			if hadQueued {
				p.axql.notice = fmt.Sprintf("Partial UPDATE: %d session%s %s before error — remaining queued statements stopped; press r to refresh", partialApplied, plural(partialApplied), pastVerb)
			} else {
				p.axql.notice = fmt.Sprintf("Partial UPDATE: %d session%s %s before error — press r to refresh", partialApplied, plural(partialApplied), pastVerb)
			}
			p.refreshAfterAXQLMutation()
			p.syncAXQLPreview()
			return
		}
		p.axql.notice = "Press r to refresh preview before retrying"
		p.syncAXQLPreview()
		return
	}
	rs.pages = []service.AXQLResponse{appliedResp}
	rs.pageCache = nil
	rs.pageIdx = 0
	rs.rowCursor, rs.rowTop = 0, 0
	rs.appliedDone = true
	rs.partialApplied = 0
	rs.partialFailed = nil
	p.axql.errText, p.axql.errHint = "", ""
	if appliedResp.Applied > 0 {
		p.axql.mutated = true
		p.refreshAfterAXQLMutation()
	}
	switch {
	case rs.isDelete:
		p.axql.notice = fmt.Sprintf("Deleted %d local AX record%s", appliedResp.Applied, plural(appliedResp.Applied))
	case isCreate:
		location, muxLabel := axqlCreateLabels(appliedResp.Host, appliedResp.DestinationMux)
		p.axql.notice = fmt.Sprintf("Created %s %q (Client: %s)", location, sanitizeAXQLDisplay(appliedResp.Destination), muxLabel)
	case isPlace:
		p.axql.notice = fmt.Sprintf("Applied: %d session%s placed in %q", appliedResp.Applied, plural(appliedResp.Applied), sanitizeAXQLDisplay(appliedResp.Destination))
	case isMetadata:
		if appliedResp.Unchanged > 0 {
			p.axql.notice = fmt.Sprintf("Applied: %d session%s updated (%d unchanged)", appliedResp.Applied, plural(appliedResp.Applied), appliedResp.Unchanged)
		} else {
			p.axql.notice = fmt.Sprintf("Applied: %d session%s updated", appliedResp.Applied, plural(appliedResp.Applied))
		}
	default:
		p.axql.notice = fmt.Sprintf("Applied: %d session%s archived", appliedResp.Applied, plural(appliedResp.Applied))
	}
	p.axql.notice = axqlWritePrefix(appliedResp.Host) + p.axql.notice
	p.syncAXQLPreview()

	if p.axql.hasQueuedStatements() {
		p.runAXQLQueueUntilPauseOrDone(false)
	}
}

func formatKeySample(keys []string, limit int) string {
	if len(keys) == 0 {
		return ""
	}
	n := min(len(keys), limit)
	parts := make([]string, n)
	for i := range n {
		parts[i] = sanitizeAXQLDisplay(keys[i])
	}
	out := strings.Join(parts, ", ")
	if len(keys) > n {
		out += fmt.Sprintf(" +%d", len(keys)-n)
	}
	return out
}

// A Visual selection, even an empty one, must never widen to the cursor statement.
func (p *picker) worksheetSelection() (string, int, bool) {
	if n := p.axql.nvim; n != nil {
		return n.selection, n.start, n.visual
	}
	lo, hi, ok := p.axql.ed.selectionRange()
	if !ok {
		return "", 0, p.axql.ed.mode == axqlModeVisual
	}
	return p.axql.ed.text[lo:hi], lo, true
}

func (p *picker) activeAXQLForSave() (string, error) {
	if !p.axql.focused && p.axqlResultsActive() {
		if rs := p.axql.activeResult(); rs != nil && strings.TrimSpace(rs.stmt.Text) != "" {
			return rs.stmt.Text, nil
		}
	}
	if text, _, selected := p.worksheetSelection(); selected {
		return text, nil
	}
	stmts, err := axql.SplitStatements(p.axql.ed.text)
	if err != nil {
		return "", err
	}
	if len(stmts) > 1 {
		if stmt, ok, err := axql.StatementAt(p.axql.ed.text, p.axql.ed.cursor); err != nil {
			return "", err
		} else if ok {
			return stmt.Text, nil
		}
	}
	return p.axql.ed.text, nil
}

func (p *picker) loadSavedAXQLQuery() {
	if p.axql.nvim != nil {
		s, ok := p.nvimSnapshot()
		if !ok {
			return
		}
		if s.Modified {
			p.axql.errText = "Use :w to keep the draft or :q! to discard before loading"
			return
		}
	}
	names, err := queryfile.List()
	if err != nil {
		p.setAXQLError(err)
		return
	}
	if len(names) == 0 {
		p.axql.notice = "No saved .axql queries yet — press Ctrl-S to save one"
		return
	}
	display := make([]string, len(names))
	for i, name := range names {
		display[i] = sanitizeAXQLDisplay(name) + queryfile.Ext
	}
	chosen, _, ok := chooseItems(p.sc, func(q string) []int {
		return filterIndices(names, q, func(s string) string { return s + queryfile.Ext })
	}, func(q string, matches []int, menu *menuState) []string {
		labels := make([]string, len(matches))
		for i, idx := range matches {
			labels[i] = display[idx]
		}
		return p.overlay(chooseBox(p.sc, "Load saved AXQL query (.axql)", "saved ❯ ", q, labels, nil, menu))
	}, chooseOptions{vim: p.Config.PopupVimOn(), resetOnQuery: true})
	if !ok || chosen < 0 || chosen >= len(names) {
		return
	}
	name := names[chosen]
	content, err := queryfile.Load(name)
	if err == nil {
		if p.axql.nvim != nil {
			p.stopNvim()
		}
		err = p.axql.ed.setText(content)
	}
	if err != nil {
		p.axql.errText = fmt.Sprintf("Cannot load %s%s: %s", sanitizeAXQLDisplay(name), queryfile.Ext, sanitizeAXQLDisplay(err.Error()))
		p.axql.errHint = ""
		return
	}
	// If a loaded .axql file ends with a trailing POSIX newline, position the
	// cursor on the last statement rather than on the trailing blank line.
	if stmts, splitErr := axql.SplitStatements(p.axql.ed.text); splitErr == nil && len(stmts) > 0 {
		if _, onStmt, _ := axql.StatementAt(p.axql.ed.text, p.axql.ed.cursor); !onStmt {
			p.axql.ed.cursor = clampByteCursor(p.axql.ed.text, stmts[len(stmts)-1].FullSpan.End)
			p.axql.ed.recomputeCompletions()
		}
	}
	p.axql.savedName = name
	p.axql.initialized = true
	review := config.CheckStoredAXQL(p.axql.ed.text)
	p.axql.reviewLike = review != nil
	p.axql.clearResults()
	p.axql.errText, p.axql.errHint = "", ""
	p.axql.open = true
	p.setAXQLFocus(true)
	p.syncAXQLDraft()
	p.persistAXQLDraft()
	p.axql.notice = fmt.Sprintf("Loaded %s%s — press Shift-Enter or Ctrl-R to run", sanitizeAXQLDisplay(name), queryfile.Ext)
	if review != nil {
		p.axql.notice = review.Error()
	}
	p.startNativeWorksheet()
	p.restoreNativePreviewAfterAXQL()
}

func (p *picker) saveCurrentAXQLQuery() {
	toSave, err := p.activeAXQLForSave()
	if err != nil {
		p.setAXQLError(err)
		return
	}
	if strings.TrimSpace(toSave) == "" {
		p.axql.notice = "Nothing to save — enter an AXQL query first"
		return
	}
	rawName, accepted := p.sc.editText(p.axql.savedName, func(text string) []string {
		return p.overlay(p.sc.textBox("save .axql ❯ ", "Query name (without .axql) · Enter saves · Esc cancels", sanitizeAXQLDisplay(text)))
	})
	if !accepted {
		return
	}
	name := strings.TrimSpace(rawName)
	if name == "" {
		return
	}
	err = queryfile.Save(name, toSave, false)
	if errors.Is(err, os.ErrExist) {
		if !p.askConfirm(fmt.Sprintf("Overwrite saved query %s%s?", sanitizeAXQLDisplay(name), queryfile.Ext)) {
			p.axql.notice = "Save cancelled"
			return
		}
		err = queryfile.Save(name, toSave, true)
	}
	if err != nil {
		p.setAXQLError(err)
		return
	}
	rs := p.axql.activeResult()
	if p.axql.focused || rs == nil || rs.named == nil {
		p.axql.savedName = name
		if n := p.axql.nvim; n != nil {
			n.mu.Lock()
			n.name = name
			n.mu.Unlock()
		}
		p.syncAXQLDraft()
		p.persistAXQLDraft()
	}
	p.axql.errText, p.axql.errHint = "", ""
	p.axql.notice = fmt.Sprintf("Saved %s%s", sanitizeAXQLDisplay(name), queryfile.Ext)
	if review := config.CheckStoredAXQL(toSave); review != nil {
		p.axql.notice += " — " + review.Error()
	}
}
