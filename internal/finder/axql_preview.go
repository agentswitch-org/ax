package finder

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/messageindex"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

const (
	maxAXQLPreviewCellBytes    = 4096
	maxAXQLPreviewMessageBytes = 64 << 10
	maxAXQLPreviewLines        = 256
	axqlMessagePreviewPref     = "\x00axql-msg:"
	axqlMessagePreviewTimeout  = 3 * time.Second
)

var errFoundAXQLMessage = errors.New("axql: found target message")

type previewKind uint8

const (
	previewKindNone previewKind = iota
	previewKindSession
	previewKindAXQLRow
)

// previewSubject carries exact, fail-closed identity for the currently
// selected grid row so both immediate detail rendering and lazy
// Session/message preview loaders never infer identity from projected column
// names or fall back from SessionKeys to opaque row Keys.
type previewSubject struct {
	kind       previewKind
	session    session.Session
	hasSession bool

	entity      string
	rowKey      string
	sessionKey  string
	aggregated  bool
	isUpdate    bool
	isCreate    bool
	appliedDone bool
	resultIdx   int
	pageIdx     int
	rowIdx      int
	resp        service.AXQLResponse
	rs          *axqlResultSet
}

type axqlPreviewTarget uint8

const (
	axqlPreviewRowDetail axqlPreviewTarget = iota
	axqlPreviewSessionTranscript
	axqlPreviewVerifiedMessage
)

type axqlPreviewRenderSig struct {
	rowKey      string
	rowFP       uint64
	width       int
	hasSession  bool
	sessionName string
	msgKey      string
	verified    bool
}

type axqlPreviewState struct {
	cancel      context.CancelFunc
	loadingID   previewID
	failedID    previewID
	lastRender  axqlPreviewRenderSig
	detailRuns  int
	messageRuns int
}

var (
	axqlPreviewMu     sync.Mutex
	axqlPreviewStates = map[*picker]*axqlPreviewState{}
)

func (p *picker) axqlPreviewState(create bool) *axqlPreviewState {
	axqlPreviewMu.Lock()
	defer axqlPreviewMu.Unlock()
	st := axqlPreviewStates[p]
	if st == nil && create {
		st = &axqlPreviewState{}
		axqlPreviewStates[p] = st
	}
	return st
}

func (p *picker) clearAXQLLoadingID() {
	if st := p.axqlPreviewState(false); st != nil {
		st.loadingID = previewID{}
	}
}

func (p *picker) cancelAXQLPreviewFetch() {
	if st := p.axqlPreviewState(false); st != nil {
		if st.cancel != nil {
			st.cancel()
			st.cancel = nil
		}
		st.loadingID = previewID{}
	}
}

func (p *picker) clearAXQLPreviewState() bool {
	axqlPreviewMu.Lock()
	st := axqlPreviewStates[p]
	delete(axqlPreviewStates, p)
	axqlPreviewMu.Unlock()
	if st != nil && st.cancel != nil {
		st.cancel()
	}
	return st != nil
}

func axqlHostAllowsSession(queryHost, sessionHost string) bool {
	switch queryHost {
	case "":
		return true
	case "local":
		return sessionHost == ""
	default:
		return sessionHost == queryHost
	}
}

func (p *picker) currentPreviewSubject() previewSubject {
	if p.axqlResultsActive() {
		rs := p.axql.activeResult()
		resp, ok := p.axql.currentResp()
		if !ok || rs == nil {
			return previewSubject{kind: previewKindNone}
		}
		agg := axqlResponseIsAggregated(resp, rs)
		subj := previewSubject{
			kind:        previewKindAXQLRow,
			entity:      resp.Entity,
			aggregated:  agg,
			isUpdate:    rs.isUpdate,
			isCreate:    rs.isCreate || resp.Kind == string(axql.StmtCreate) || resp.Action == "create",
			appliedDone: rs.appliedDone,
			resultIdx:   p.axql.resultIdx,
			pageIdx:     rs.pageIdx,
			rowIdx:      -1,
			resp:        resp,
			rs:          rs,
		}
		if len(resp.Rows) > 0 && rs.rowCursor >= 0 && rs.rowCursor < len(resp.Rows) {
			idx := rs.rowCursor
			subj.rowIdx = idx
			if idx < len(resp.Keys) && validAXQLKey(resp.Keys[idx]) {
				subj.rowKey = resp.Keys[idx]
			}
			// Strictly populate sessionKey from resp.SessionKeys on non-aggregated
			// Session-owning SELECT results — never from resp.Keys or column names.
			// Host scope is also verified so a forged cross-host SessionKey can never
			// authorize a different host's preview.
			if !rs.isUpdate && !agg && axql.HasSessionOwner(resp.Entity) && len(resp.SessionKeys) == len(resp.Rows) && validAXQLKey(resp.SessionKeys[idx]) {
				subj.sessionKey = resp.SessionKeys[idx]
				if sess, reason := p.exactSessionForAXQLKey(subj.sessionKey); reason == "" && axqlHostAllowsSession(rs.host, sess.Host) {
					subj.session = sess
					subj.hasSession = true
				}
			}
		}
		return subj
	}
	s, ok := p.cur()
	if !ok {
		return previewSubject{kind: previewKindNone}
	}
	return previewSubject{
		kind:       previewKindSession,
		session:    s,
		hasSession: true,
		sessionKey: session.Key(s),
	}
}

func hasLocalPreviewSource(s session.Session) bool {
	if s.Host != "" {
		return false
	}
	if s.LivePane != "" {
		return true
	}
	format := session.FormatForSession(s)
	switch {
	case format == "opencode":
		return s.Database != "" || s.File != ""
	case strings.HasPrefix(format, "adapter:"):
		return strings.TrimPrefix(format, "adapter:") != ""
	default:
		return s.File != ""
	}
}

func isAuthorizedLocalMessagePreviewSession(s session.Session) bool {
	if s.Host != "" || s.NonAgent || s.ObservedOnly || s.AmbiguousHistory || s.LivePane != "" {
		return false
	}
	if s.ID == "" || strings.Contains(s.ID, "/") || adopt.IsNonAgentID(s.ID) || adopt.IsNativeID(s.ID) || axdir.ValidateSessionID(s.ID) != nil {
		return false
	}
	format := session.FormatForSession(s)
	switch {
	case format == "opencode":
		return s.Database != ""
	case strings.HasPrefix(format, "adapter:"):
		return strings.TrimPrefix(format, "adapter:") != ""
	default:
		return s.File != ""
	}
}

func isCanonicalAXQLMessageKey(key string) bool {
	const prefix = "msg:"
	if !strings.HasPrefix(key, prefix) || len(key) != len(prefix)+32 {
		return false
	}
	for i := len(prefix); i < len(key); i++ {
		c := key[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func fnvMixByte(h uint64, b byte) uint64 {
	return (h ^ uint64(b)) * 1099511628211
}

func fnvMixUint64(h, v uint64) uint64 {
	for range 8 {
		h = fnvMixByte(h, byte(v))
		v >>= 8
	}
	return h
}

func fnvMixString(h uint64, s string) uint64 {
	h = fnvMixUint64(h, uint64(len(s)))
	for i := 0; i < len(s); i++ {
		h = fnvMixByte(h, s[i])
	}
	return fnvMixByte(h, 0xff)
}

func fnvMixAXQLValue(h uint64, v any) uint64 {
	switch x := v.(type) {
	case nil:
		return fnvMixByte(h, 'N')
	case string:
		return fnvMixString(fnvMixByte(h, 'S'), x)
	case bool:
		if x {
			return fnvMixByte(h, 'T')
		}
		return fnvMixByte(h, 'F')
	case int:
		return fnvMixUint64(fnvMixByte(h, 'I'), uint64(x))
	case int64:
		return fnvMixUint64(fnvMixByte(h, 'I'), uint64(x))
	case uint64:
		return fnvMixUint64(fnvMixByte(h, 'U'), x)
	case float64:
		return fnvMixUint64(fnvMixByte(h, 'D'), math.Float64bits(x))
	case time.Time:
		return fnvMixUint64(fnvMixByte(h, 'M'), uint64(x.UnixNano()))
	default:
		return fnvMixString(fnvMixByte(h, '?'), fmt.Sprint(x))
	}
}

func axqlRowDetailFingerprint(subj previewSubject) uint64 {
	var h uint64 = 14695981039346656037
	resp := subj.resp
	h = fnvMixUint64(h, uint64(len(resp.Columns)))
	for _, col := range resp.Columns {
		h = fnvMixString(h, col)
	}
	if subj.rowIdx >= 0 && subj.rowIdx < len(resp.Rows) {
		row := resp.Rows[subj.rowIdx]
		h = fnvMixUint64(h, uint64(len(row)))
		for _, cell := range row {
			h = fnvMixAXQLValue(h, cell)
		}
	}
	if subj.rs != nil {
		h = fnvMixString(h, subj.rs.stmt.Text)
		h = fnvMixString(h, subj.rs.pendingToken)
	}
	h = fnvMixString(h, resp.Kind)
	h = fnvMixString(h, resp.Action)
	h = fnvMixString(h, resp.RequestedStatus)
	h = fnvMixString(h, resp.Confirm)
	h = fnvMixAXQLValue(h, resp.RequiresConfirm)
	h = fnvMixUint64(h, uint64(resp.Total))
	h = fnvMixUint64(h, uint64(resp.Applied))
	h = fnvMixUint64(h, uint64(resp.Unchanged))
	h = fnvMixUint64(h, uint64(resp.AlreadyArchived))
	h = fnvMixUint64(h, uint64(resp.AlreadyPlaced))
	h = fnvMixUint64(h, uint64(resp.WillResume))
	h = fnvMixUint64(h, uint64(resp.WillUnarchive))
	h = fnvMixUint64(h, uint64(resp.WillMove))
	h = fnvMixUint64(h, uint64(resp.WillPrefer))
	h = fnvMixUint64(h, uint64(resp.SnapshotAt.UnixNano()))
	h = fnvMixUint64(h, uint64(resp.ExpiresAt.UnixNano()))
	if subj.isUpdate {
		h = fnvMixString(h, resp.Host)
		h = fnvMixString(h, resp.Preview)
		if subj.isCreate {
			h = fnvMixString(h, resp.Destination)
			h = fnvMixString(h, resp.DestinationMux)
			h = fnvMixString(h, resp.DestinationParentID)
		}
		if subj.rs != nil {
			h = fnvMixUint64(h, uint64(len(subj.rs.partialFailed)))
			for _, fk := range subj.rs.partialFailed {
				h = fnvMixString(h, fk)
			}
		}
	}
	return h
}

func (p *picker) axqlPreviewWidth() int {
	if p.sc == nil {
		return 78
	}
	w := p.geometry().preview.w - 1
	if w < 16 {
		return max(16, p.sc.cols-p.sidebarWidth()-2)
	}
	return w
}

func (p *picker) axqlPreviewRowKey(subj previewSubject) string {
	partial := 0
	pending := false
	if subj.rs != nil {
		partial = subj.rs.partialApplied
		pending = subj.rs.pendingToken != ""
	}
	return fmt.Sprintf("axql:%d:%d:%d:%s:%s:%s:%v:%d:%v:%d",
		subj.resultIdx, subj.pageIdx, subj.rowIdx, subj.entity, subj.rowKey, subj.sessionKey, subj.appliedDone, partial, pending, len(subj.resp.Rows))
}

func (p *picker) axqlPreviewPlan(subj previewSubject) (axqlPreviewTarget, previewID) {
	if subj.kind != previewKindAXQLRow || subj.isUpdate || subj.aggregated || !subj.hasSession || subj.sessionKey == "" {
		return axqlPreviewRowDetail, previewID{}
	}
	s := subj.session
	if subj.entity == axql.EntityMessages {
		if !isAuthorizedLocalMessagePreviewSession(s) || !isCanonicalAXQLMessageKey(subj.rowKey) {
			return axqlPreviewRowDetail, previewID{}
		}
		return axqlPreviewVerifiedMessage, previewID{
			key:   session.Key(s),
			query: axqlMessagePreviewPref + subj.rowKey,
		}
	}
	if s.Host != "" && p.RemotePreview == nil {
		return axqlPreviewRowDetail, previewID{}
	}
	if s.Host == "" && !hasLocalPreviewSource(s) {
		return axqlPreviewRowDetail, previewID{}
	}
	return axqlPreviewSessionTranscript, previewID{key: session.Key(s), query: ""}
}

func (p *picker) showAXQLRowDetail(subj previewSubject) {
	width := p.axqlPreviewWidth()
	key := p.axqlPreviewRowKey(subj)
	sig := axqlPreviewRenderSig{
		rowKey:      key,
		rowFP:       axqlRowDetailFingerprint(subj),
		width:       width,
		hasSession:  subj.hasSession,
		sessionName: cmp.Or(subj.session.Name, subj.session.Title),
	}
	st := p.axqlPreviewState(true)
	if st.lastRender == sig && p.previewKey == key && p.shownPreview == (previewID{}) && len(p.preview) > 0 {
		return
	}
	changed := p.previewKey != key || p.shownPreview != (previewID{})
	p.preview = p.renderAXQLRowDetail(subj, width)
	p.matchLines = nil
	p.matchIdx = 0
	p.shownPreview = previewID{}
	st.loadingID = previewID{}
	st.lastRender = sig
	st.detailRuns++
	p.previewKey = key
	if changed {
		p.previewTop = 0
		p.previewLeft = 0
		p.previewStick = false
	}
	p.placePreview()
}

func (p *picker) loadingAXQLPreview(target axqlPreviewTarget, subj previewSubject, id previewID) {
	st := p.axqlPreviewState(true)
	p.shownPreview = previewID{}
	st.loadingID = id
	st.lastRender = axqlPreviewRenderSig{}
	p.previewKey = id.key
	p.previewStick = target == axqlPreviewSessionTranscript
	label := "loading preview"
	if target == axqlPreviewVerifiedMessage {
		label = "loading message"
	} else if subj.session.Host != "" && p.RemotePreview != nil {
		label += " from " + sanitizeAXQLDisplay(subj.session.Host)
	}
	p.preview, p.matchLines = []string{"", "  " + label + " …"}, nil
	p.previewTop, p.previewLeft = 0, 0
}

func (p *picker) applyAXQLCachedPreview(result previewResult, target axqlPreviewTarget, subj previewSubject) {
	if result.unavailable {
		p.showAXQLRowDetail(subj)
		return
	}
	st := p.axqlPreviewState(true)
	if target == axqlPreviewVerifiedMessage && result.msg != nil {
		width := p.axqlPreviewWidth()
		sig := axqlPreviewRenderSig{
			rowKey:      result.key,
			msgKey:      subj.rowKey,
			width:       width,
			hasSession:  subj.hasSession,
			sessionName: cmp.Or(subj.session.Name, subj.session.Title),
			verified:    true,
		}
		if p.shownPreview == result.previewID && st.lastRender == sig && len(p.preview) > 0 {
			return
		}
		lines := p.renderAXQLVerifiedMessage(subj, *result.msg, width)
		changed := p.shownPreview != result.previewID
		p.preview, p.matchLines = lines, nil
		p.matchIdx = 0
		p.shownPreview = result.previewID
		st.loadingID = previewID{}
		st.lastRender = sig
		st.messageRuns++
		p.previewKey = result.key
		if changed {
			p.previewTop = 0
			p.previewLeft = 0
			p.previewStick = false
		}
		p.placePreview()
		return
	}
	st.lastRender = axqlPreviewRenderSig{}
	p.usePreview(result)
}

func (p *picker) loadAXQLPreviewSync(target axqlPreviewTarget, subj previewSubject, id previewID) previewResult {
	if target == axqlPreviewVerifiedMessage {
		ctx, cancel := context.WithTimeout(context.Background(), axqlMessagePreviewTimeout)
		defer cancel()
		return loadAXQLMessagePreview(ctx, p.View, subj.session, subj.sessionKey, subj.rowKey, id)
	}
	return previewLines(p.View, p.mx, nil, subj.session, "")
}

func (p *picker) kickAXQLPreviewFetch(target axqlPreviewTarget, subj previewSubject, id previewID) {
	if target == axqlPreviewVerifiedMessage {
		p.kickAXQLMessageFetch(subj, id)
		return
	}
	p.kickPreviewFetch(subj.session, "", nil)
}

func (p *picker) kickAXQLMessageFetch(subj previewSubject, id previewID) {
	if p.fetching[id] || p.previewReady == nil {
		return
	}
	if p.fetching == nil {
		p.fetching = map[previewID]bool{}
	}
	p.cancelAXQLPreviewFetch()
	ctx, cancel := context.WithTimeout(context.Background(), axqlMessagePreviewTimeout)
	st := p.axqlPreviewState(true)
	st.cancel = cancel
	st.loadingID = id
	p.fetching[id] = true
	v, ready, done := p.View, p.previewReady, p.done
	s, sessionKey, msgKey := subj.session, subj.sessionKey, subj.rowKey
	go func() {
		defer cancel()
		stopDone := make(chan struct{})
		if done != nil {
			go func() {
				select {
				case <-done:
					cancel()
				case <-stopDone:
				}
			}()
			defer close(stopDone)
		}
		defer func() {
			if r := recover(); r != nil {
				axlog.Printf("axql message preview panic: %v", r)
				select {
				case ready <- previewResult{previewID: id, rev: previewRevision{file: s.File, identity: previewSource(v, s)}, unavailable: true}:
				case <-done:
				}
			}
		}()
		result := loadAXQLMessagePreview(ctx, v, s, sessionKey, msgKey, id)
		select {
		case ready <- result:
		case <-done:
		}
	}()
}

// loadAXQLMessagePreview scans ONLY the single authorized local Session and
// stops immediately on the exact immutable SHA-256 msg:<hex> key (zero
// overfetch, never remote history, never substitutes a different message).
func loadAXQLMessagePreview(ctx context.Context, v View, s session.Session, sessionKey, msgKey string, id previewID) previewResult {
	res := previewResult{
		previewID: id,
		rev:       previewRevisionFor(s),
	}
	res.rev.identity = previewSource(v, s)
	if !isAuthorizedLocalMessagePreviewSession(s) || !isCanonicalAXQLMessageKey(msgKey) {
		res.unavailable = true
		return res
	}
	var (
		matched messageindex.Message
		found   bool
	)
	err := messageindex.Scan(ctx, v.Config, []session.Session{s}, messageindex.Options{}, func(m messageindex.Message) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if m.SessionID != s.ID {
			return nil
		}
		if service.AXQLMessageKey(sessionKey, m) == msgKey {
			matched = m
			found = true
			return errFoundAXQLMessage
		}
		return nil
	})
	if found {
		cp := matched
		res.msg = &cp
		return res
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		res.canceled = true
		return res
	}
	res.unavailable = true
	return res
}

func (p *picker) storeAXQLPreviewResult(result previewResult, subj previewSubject, wantID previewID) {
	if result.unavailable && subj.session.Host != "" {
		p.axqlPreviewState(true).failedID = wantID
		return
	}
	p.cachePreview(result)
}

func (p *picker) syncAXQLPreview() {
	subj := p.currentPreviewSubject()
	if subj.kind != previewKindAXQLRow {
		p.clearPreview()
		return
	}
	st := p.axqlPreviewState(true)
	target, wantID := p.axqlPreviewPlan(subj)
	if st.failedID != wantID {
		st.failedID = previewID{}
	}
	if target == axqlPreviewRowDetail {
		p.cancelAXQLPreviewFetch()
		p.previewDirty = false
		p.showAXQLRowDetail(subj)
		return
	}
	if st.failedID == wantID {
		p.cancelAXQLPreviewFetch()
		p.previewDirty = false
		p.showAXQLRowDetail(subj)
		return
	}
	if cached, ok := p.previewCache[wantID]; ok && cached.rev.belongs(p.View, subj.session) {
		if target == axqlPreviewVerifiedMessage && !cached.rev.same(subj.session) {
			// Never display stale private message content when the backing
			// transcript revision changed (e.g. replaced at the same path).
			p.evictPreviewKey(wantID)
		} else {
			p.cancelAXQLPreviewFetch()
			p.touchPreviewLRU(wantID)
			p.previewDirty = false
			p.applyAXQLCachedPreview(cached, target, subj)
			if !cached.rev.same(subj.session) {
				if p.previewReady == nil {
					fresh := p.loadAXQLPreviewSync(target, subj, wantID)
					p.storeAXQLPreviewResult(fresh, subj, wantID)
					p.applyAXQLCachedPreview(fresh, target, subj)
				} else {
					p.kickAXQLPreviewFetch(target, subj, wantID)
				}
			}
			return
		}
	}
	if p.previewReady == nil {
		p.previewDirty = false
		result := p.loadAXQLPreviewSync(target, subj, wantID)
		p.storeAXQLPreviewResult(result, subj, wantID)
		p.applyAXQLCachedPreview(result, target, subj)
		return
	}
	if st.loadingID == wantID && p.fetching[wantID] {
		return
	}
	if st.loadingID != wantID || p.shownPreview != (previewID{}) {
		p.cancelAXQLPreviewFetch()
		p.loadingAXQLPreview(target, subj, wantID)
	}
	p.previewDirty = true
	p.previewReset = true
}

func (p *picker) buildAXQLPreview() {
	subj := p.currentPreviewSubject()
	if subj.kind != previewKindAXQLRow {
		p.clearPreview()
		return
	}
	st := p.axqlPreviewState(true)
	target, wantID := p.axqlPreviewPlan(subj)
	if st.failedID != wantID {
		st.failedID = previewID{}
	}
	if target == axqlPreviewRowDetail || st.failedID == wantID {
		p.cancelAXQLPreviewFetch()
		p.showAXQLRowDetail(subj)
		return
	}
	if cached, ok := p.previewCache[wantID]; ok && cached.rev.belongs(p.View, subj.session) {
		if target == axqlPreviewVerifiedMessage && !cached.rev.same(subj.session) {
			p.evictPreviewKey(wantID)
		} else {
			p.cancelAXQLPreviewFetch()
			p.touchPreviewLRU(wantID)
			p.applyAXQLCachedPreview(cached, target, subj)
			if !cached.rev.same(subj.session) {
				if p.previewReady == nil {
					fresh := p.loadAXQLPreviewSync(target, subj, wantID)
					p.storeAXQLPreviewResult(fresh, subj, wantID)
					p.applyAXQLCachedPreview(fresh, target, subj)
				} else {
					p.kickAXQLPreviewFetch(target, subj, wantID)
				}
			}
			return
		}
	}
	if p.previewReady == nil {
		result := p.loadAXQLPreviewSync(target, subj, wantID)
		p.storeAXQLPreviewResult(result, subj, wantID)
		p.applyAXQLCachedPreview(result, target, subj)
		return
	}
	p.loadingAXQLPreview(target, subj, wantID)
	p.kickAXQLPreviewFetch(target, subj, wantID)
}

func (p *picker) renderAXQLVerifiedMessage(subj previewSubject, msg messageindex.Message, width int) []string {
	width = max(16, width)
	var lines []string
	addLine := func(s string) bool {
		if len(lines) >= maxAXQLPreviewLines {
			return false
		}
		lines = append(lines, s)
		return true
	}

	var hdr strings.Builder
	hdr.WriteString("messages")
	if msg.Seq > 0 {
		fmt.Fprintf(&hdr, " · #%d", msg.Seq)
	}
	if role := sanitizeAXQLDisplay(msg.Role); role != "" {
		hdr.WriteString(" · " + role)
	}
	if !msg.Timestamp.IsZero() {
		hdr.WriteString(" · " + msg.Timestamp.UTC().Format("2006-01-02 15:04 UTC"))
	}
	addLine(view.ANSI("1;36", view.Clip(hdr.String(), width)))

	idLine := "Session: " + sanitizeAXQLDisplay(subj.sessionKey)
	if subj.hasSession {
		if name := sanitizeAXQLDisplay(cmp.Or(subj.session.Name, subj.session.Title)); name != "" {
			idLine += " (" + name + ")"
		}
	}
	addLine(view.ANSI(axqlMutedStyle, view.Clip(idLine, width)))

	if subj.rowKey != "" {
		addLine(view.ANSI(axqlMutedStyle, view.Clip("Message: "+sanitizeAXQLDisplay(subj.rowKey), width)))
	}
	if origin := sanitizeAXQLDisplay(msg.Origin); origin != "" {
		metaLine := "Origin: " + origin
		if sender := sanitizeAXQLDisplay(msg.SenderSessionID); sender != "" {
			metaLine += " · sender " + sender
		}
		addLine(view.ANSI(axqlMutedStyle, view.Clip(metaLine, width)))
	}

	addLine("")
	body := sanitizeAXQLPreviewValue(msg.Content, maxAXQLPreviewMessageBytes)
	if body == "" {
		addLine(view.ANSI(axqlMutedStyle, "(empty message)"))
		return lines
	}
	for _, para := range strings.Split(body, "\n") {
		if len(lines) >= maxAXQLPreviewLines-1 {
			lines = append(lines, view.ANSI(axqlMutedStyle, "… (preview truncated)"))
			break
		}
		if para == "" {
			addLine("")
			continue
		}
		for _, wl := range wrapAXQLText("", "", para, width) {
			if len(lines) >= maxAXQLPreviewLines-1 {
				lines = append(lines, view.ANSI(axqlMutedStyle, "… (preview truncated)"))
				return lines
			}
			addLine(wl)
		}
	}
	return lines
}

func (p *picker) renderAXQLRowDetail(subj previewSubject, width int) []string {
	width = max(16, width)
	resp := subj.resp
	rs := subj.rs
	entity := cmp.Or(sanitizeAXQLDisplay(subj.entity), "sessions")

	var lines []string
	addLine := func(s string) bool {
		if len(lines) >= maxAXQLPreviewLines {
			return false
		}
		lines = append(lines, s)
		return true
	}

	var hdr strings.Builder
	if subj.isUpdate {
		hdr.WriteString(axqlWritePrefix(resp.Host))
	}
	hdr.WriteString(entity)
	switch {
	case rs != nil && rs.isDelete && subj.appliedDone:
		hdr.WriteString(" (DELETE applied)")
	case rs != nil && rs.isDelete:
		hdr.WriteString(" (DELETE preview)")
	case subj.isCreate && subj.appliedDone:
		hdr.WriteString(" (CREATE applied)")
	case subj.isCreate:
		hdr.WriteString(" (CREATE preview)")
	case subj.isUpdate && subj.appliedDone:
		hdr.WriteString(" (UPDATE applied)")
	case subj.isUpdate && rs != nil && rs.partialApplied > 0:
		hdr.WriteString(" (UPDATE partial)")
	case subj.isUpdate:
		hdr.WriteString(" (UPDATE preview)")
	case subj.aggregated:
		hdr.WriteString(" (grouped)")
	case rs != nil && len(rs.sources) > 1:
		hdr.WriteString(" (joined)")
	}
	if subj.rowIdx >= 0 && len(resp.Rows) > 0 {
		startRow := 0
		if rs != nil {
			for i := 0; i < rs.pageIdx && i < len(rs.pages); i++ {
				startRow += len(rs.pages[i].Rows)
			}
		}
		total := max(resp.Total, startRow+len(resp.Rows))
		fmt.Fprintf(&hdr, " · row %d/%d", startRow+subj.rowIdx+1, total)
	}
	addLine(view.ANSI("1;36", hdr.String()))

	if subj.sessionKey != "" {
		idLine := "Session: " + sanitizeAXQLDisplay(subj.sessionKey)
		if subj.hasSession {
			if name := sanitizeAXQLDisplay(cmp.Or(subj.session.Name, subj.session.Title)); name != "" {
				idLine += " (" + name + ")"
			}
		} else {
			idLine += " (not in picker)"
		}
		addLine(view.ANSI(axqlMutedStyle, idLine))
	}
	if subj.entity == axql.EntityMessages && subj.rowKey != "" {
		addLine(view.ANSI(axqlMutedStyle, "Message: "+sanitizeAXQLDisplay(subj.rowKey)))
	}

	if subj.isUpdate && resp.Preview != "" {
		style := "1;33"
		if subj.appliedDone {
			style = "1;32"
		}
		for _, ln := range wrapAXQLText("", "", resp.Preview, width) {
			if !addLine(view.ANSI(style, ln)) {
				break
			}
		}
	}
	if rs != nil && rs.partialApplied > 0 {
		addLine(view.ANSI("1;33", fmt.Sprintf("Partial apply: %d applied, %d failed", rs.partialApplied, len(rs.partialFailed))))
		for i, fk := range rs.partialFailed {
			if i >= 5 {
				addLine(view.ANSI(axqlMutedStyle, fmt.Sprintf("  +%d more failed", len(rs.partialFailed)-i)))
				break
			}
			addLine(view.ANSI("31", "  failed: "+sanitizeAXQLDisplay(fk)))
		}
	}

	if subj.rowIdx < 0 || subj.rowIdx >= len(resp.Rows) {
		addLine("")
		if subj.isCreate {
			dest := sanitizeAXQLDisplay(resp.Destination)
			_, muxLabel := axqlCreateLabels(resp.Host, resp.DestinationMux)
			addLine(view.ANSI("1;36", "destination: ") + dest)
			addLine(view.ANSI("1;36", "Client: ") + muxLabel)
			if resp.DestinationParentID != "" {
				addLine(view.ANSI("1;36", "parent_id: ") + sanitizeAXQLDisplay(resp.DestinationParentID))
			}
		} else {
			addLine(view.ANSI(axqlMutedStyle, "No row selected"))
		}
		return lines
	}

	row := resp.Rows[subj.rowIdx]
	addLine("")
	for ci, rawCol := range resp.Columns {
		if len(lines) >= maxAXQLPreviewLines-1 {
			lines = append(lines, view.ANSI(axqlMutedStyle, "… (preview truncated)"))
			break
		}
		col := sanitizeAXQLDisplay(rawCol)
		var val any
		if ci < len(row) {
			val = row[ci]
		}
		text := sanitizeAXQLPreviewValue(val, maxAXQLPreviewCellBytes)
		if !strings.ContainsRune(text, '\n') && view.Width(col)+2+view.Width(text) <= width {
			addLine(view.ANSI("1;36", col+": ") + text)
			continue
		}
		if !addLine(view.ANSI("1;36", col+":")) {
			break
		}
		for _, para := range strings.Split(text, "\n") {
			if len(lines) >= maxAXQLPreviewLines-1 {
				break
			}
			if para == "" {
				addLine("")
				continue
			}
			for _, wl := range wrapAXQLText("  ", "  ", para, width) {
				if !addLine(wl) {
					break
				}
			}
		}
	}
	return lines
}

func (p *picker) axqlPreviewFooter(rect paneRect) []string {
	subj := p.currentPreviewSubject()
	if subj.kind != previewKindAXQLRow {
		return []string{""}
	}
	entity := cmp.Or(sanitizeAXQLDisplay(subj.entity), "sessions")
	var parts []string
	parts = append(parts, entity)
	switch {
	case p.axqlSelecting() || p.previewFocused:
		parts = append(parts, "y copies")
	case subj.isUpdate && subj.rs != nil && subj.rs.pendingToken != "":
		parts = append(parts, "y confirms")
	case subj.isUpdate && subj.appliedDone:
		parts = append(parts, "applied")
	case subj.isUpdate && subj.rs != nil && subj.rs.partialApplied > 0:
		parts = append(parts, "partial apply · r refreshes")
	case subj.aggregated:
		parts = append(parts, "aggregate (read-only)")
	case subj.sessionKey != "":
		parts = append(parts, "Session "+sanitizeAXQLDisplay(subj.sessionKey))
		target, wantID := p.axqlPreviewPlan(subj)
		switch {
		case p.isPreviewLoading():
			parts = append(parts, "loading preview…")
		case target == axqlPreviewVerifiedMessage && p.shownPreview == wantID:
			parts = append(parts, "verified message")
		case target == axqlPreviewSessionTranscript && p.shownPreview == wantID:
			// Full transcript/live-pane preview active.
		case subj.hasSession:
			parts = append(parts, "row detail")
		}
		if subj.hasSession {
			parts = append(parts, "Enter opens")
		}
		if p.canApplyAXQLFilter(subj.resp) {
			parts = append(parts, "a applies")
		} else if !subj.hasSession {
			parts = append(parts, "r refreshes")
		}
	default:
		parts = append(parts, "read-only")
	}
	return []string{"  " + view.ANSI("2", view.Clip(strings.Join(parts, " · "), max(0, rect.w-2)))}
}
