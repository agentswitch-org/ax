package ternchat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/stencil-hq/tern/sdk/go/tern"
	"github.com/stencil-hq/tern/sdk/go/tern/ui"
)

const (
	defaultActivePoll = 300 * time.Millisecond
	defaultIdlePoll   = 850 * time.Millisecond
	minPollInterval   = 50 * time.Millisecond
	maxReconnectDelay = 3 * time.Second
	maxReopenAttempts = 3
)

// ResultAction describes how Run exited so the caller can detach, fall back
// to the plain PTY viewer, or replace itself with another Session viewer.
type ResultAction int

const (
	ResultDetach ResultAction = iota
	ResultFallback
	ResultSwitchSession
	ResultEnded
)

// Result summarizes how a native Tern chat session ended.
type Result struct {
	Action      ResultAction
	SessionID   string
	NextSession broker.Info
}

// RunOptions configure a native Tern TSP chat session.
type RunOptions struct {
	SessionID        string
	RunID            string
	Harness          string
	Format           string
	Dir              string
	Backend          Backend
	Picker           broker.ViewerPicker
	PendingVisit     bool
	SessionOpts      tern.Options
	RegisterClient   func(ctx context.Context, id, runID string) (io.Closer, error)
	SwitchTerminal   func(ctx context.Context, id string) (broker.Info, error)
	PauseTTY         func() error
	ResumeTTY        func() error
	StatusReport     func(state string, verified, force, clearResume bool)
	OnRebind         func(id string)
	SignalCh         <-chan os.Signal
	MaxRetainedTurns int
	PollInterval     time.Duration
	SubviewerDrain   time.Duration
}

type inputMsg struct {
	in  tern.Input
	err error
}

type snapMsg struct {
	snap Snapshot
	err  error
}

type sendResultMsg struct {
	submittedRaw  string
	submittedText string
	seq           uint64
	err           error
}

type interruptResultMsg struct {
	seq uint64
	err error
}

// Run performs the verified Tern TSP capability handshake, opens an inline
// native chat surface, and runs the interactive chat loop until detach,
// session switch, or fallback.
func Run(ctx context.Context, opts RunOptions) (Result, error) {
	if opts.Backend == nil {
		return Result{Action: ResultFallback}, errors.New("ternchat: missing backend")
	}
	if opts.SessionID == "" || opts.RunID == "" {
		return Result{Action: ResultFallback}, errors.New("ternchat: missing session or run id")
	}

	info, err := opts.Backend.Lookup(ctx, opts.SessionID, opts.RunID)
	if err != nil {
		return Result{Action: ResultFallback}, err
	}
	harnessName, formatName := harnessLabel(info, opts.Harness, opts.Format)
	dir := cmp.Or(info.Dir, opts.Dir)

	sopts := opts.SessionOpts
	if sopts.App == "" {
		sopts.App = sanitizeAppName(harnessName, formatName)
	}
	if sopts.Version == "" {
		sopts.Version = build.Display()
	}
	if len(sopts.Features) == 0 {
		sopts.Features = []string{tern.FeatureEdit, tern.FeatureUndo, tern.FeatureSend}
	}

	sess, err := tern.Connect(ctx, sopts)
	if err != nil {
		return Result{Action: ResultFallback}, err
	}
	if err := VerifyCaps(sess.Caps()); err != nil {
		_ = sess.Close()
		return Result{Action: ResultFallback}, err
	}

	c := &client{
		opts:           opts,
		sess:           sess,
		id:             cmp.Or(info.ID, opts.SessionID),
		runID:          opts.RunID,
		harness:        harnessName,
		format:         formatName,
		dir:            dir,
		nativeVerified: info.NativeVerified,
		editor:         &editorState{},
		visible:        true,
		cols:           sess.Caps().Cols,
		settled:        map[string]bool{},
		evicted:        map[string]bool{},
		memoCache:      map[string]memoSlot{},
		snapCh:         make(chan snapMsg, 1),
		sendCh:         make(chan sendResultMsg, 1),
		interruptCh:    make(chan interruptResultMsg, 1),
		maxTurns:       opts.MaxRetainedTurns,
		activePoll:     defaultActivePoll,
		idlePoll:       defaultIdlePoll,
	}
	if c.id != opts.SessionID && opts.OnRebind != nil {
		opts.OnRebind(c.id)
	}
	if c.maxTurns <= 0 {
		c.maxTurns = DefaultMaxRetainedTurns
	}
	if opts.PollInterval > 0 {
		p := max(opts.PollInterval, minPollInterval)
		c.activePoll = p
		c.idlePoll = p
	}

	if err := c.openSurface(false); err != nil {
		_ = sess.Close()
		return Result{Action: ResultFallback, SessionID: c.id}, err
	}

	if opts.RegisterClient != nil {
		reg, regErr := opts.RegisterClient(ctx, c.id, opts.RunID)
		if regErr != nil {
			c.closeClean(false)
			return Result{Action: ResultFallback, SessionID: c.id}, regErr
		}
		c.reg = reg
		defer c.closeRegistration()
	}

	if opts.Picker != nil && !opts.PendingVisit {
		opts.Picker.ViewerOpened(c.id)
	}

	// Perform initial render immediately so the pane paints without waiting on slow stores.
	if err := c.render(); err != nil {
		c.closeClean(true)
		return Result{Action: ResultFallback, SessionID: c.id}, err
	}
	_ = c.sf.Focus(composerEditorID)

	res, runErr := c.loop(ctx)
	res.SessionID = c.id
	c.closeRegistration()
	c.closeClean(!c.keepResume && res.Action != ResultFallback)
	return res, runErr
}

type client struct {
	opts        RunOptions
	sess        *tern.Session
	sf          *tern.Surface
	reg         io.Closer
	surfaceSeq  int
	reopenCount int

	id             string
	runID          string
	harness        string
	format         string
	dir            string
	model          string
	nativeVerified bool

	editor         *editorState
	turns          []session.Turn
	liveStatus     session.LiveStatus
	feedEvent      *FeedEvent
	readiness      service.ACPReadiness
	hasReadiness   bool
	prompt         *service.SessionPrompt
	ended          bool
	endReason      string
	reconnecting   bool
	reconnectErr   string
	reconnectFails int

	sending            bool
	interrupting       bool
	sendUncertain      bool
	pendingPrompt      string
	pendingTurnCount   int
	pendingSentAt      time.Time
	hasConfirmedSeq    bool
	lastConfirmedSeq   uint64
	hasInterruptedSeq  bool
	lastInterruptedSeq uint64
	notice             string
	noticeTone         ui.Tone
	needsTerminal      bool
	terminalReason     string

	prefixActive bool
	visible      bool
	cols         int
	settled      map[string]bool
	evicted      map[string]bool
	memoCache    map[string]memoSlot
	lastOSCState string
	lastResumeID string
	keepResume   bool

	maxTurns        int
	activePoll      time.Duration
	idlePoll        time.Duration
	refreshInFlight bool

	snapCh      chan snapMsg
	sendCh      chan sendResultMsg
	interruptCh chan interruptResultMsg
}

func (c *client) openSurface(adopt bool) error {
	c.surfaceSeq++
	sfID := fmt.Sprintf("ax-%s-%d", shortID(c.id), c.surfaceSeq)
	if adopt && c.sf != nil {
		sfID = c.sf.ID()
	}
	caps := c.sess.Caps()
	opts := tern.SurfaceOptions{
		ID:       sfID,
		Mode:     tern.Inline,
		Title:    fmt.Sprintf("ax · %s", cmp.Or(c.harness, c.format, shortID(c.id))),
		Chat:     true,
		Adopt:    adopt && caps.HasFeature(tern.TermFeatureAdopt),
		Discard:  true,
		Closable: false,
	}
	if caps.HasFeature(tern.TermFeatureFont) {
		opts.Font = tern.FontSans
	}
	sf, err := c.sess.Open(opts)
	if err != nil {
		return err
	}
	c.sf = sf
	clear(c.settled)
	return nil
}

func (c *client) closeRegistration() {
	if c.reg != nil {
		_ = c.reg.Close()
		c.reg = nil
	}
}

func (c *client) rebindSession(nextID string) {
	if nextID == "" || nextID == c.id {
		return
	}
	c.id = nextID
	clear(c.memoCache)
	clear(c.settled)
	if c.opts.OnRebind != nil {
		c.opts.OnRebind(nextID)
	}
}

func (c *client) closeClean(clearResume bool) {
	if c.sf != nil {
		_ = c.sf.Remove()
	}
	_ = c.sess.Close()
	if c.opts.StatusReport != nil {
		c.opts.StatusReport("", false, true, clearResume)
	}
}

func (c *client) loop(ctx context.Context) (Result, error) {
	loopCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	inCh := make(chan inputMsg, 32)
	go func() {
		for {
			in, err := c.sess.Next(loopCtx)
			select {
			case inCh <- inputMsg{in: in, err: err}:
			case <-loopCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	c.startRefresh(loopCtx)
	pollTimer := time.NewTimer(c.currentPollInterval())
	defer pollTimer.Stop()

	resetPoll := func() {
		if !pollTimer.Stop() {
			select {
			case <-pollTimer.C:
			default:
			}
		}
		if !c.ended {
			pollTimer.Reset(c.currentPollInterval())
		}
	}

	for {
		select {
		case <-ctx.Done():
			return Result{Action: ResultDetach}, ctx.Err()

		case sig := <-c.opts.SignalCh:
			switch action := classifySignal(sig); action {
			case sigResize:
				// Render adapts to updated terminal width without touching supervisor PTY.
				if err := c.render(); err != nil {
					return Result{Action: ResultFallback}, err
				}
			case sigContinue:
				c.lastOSCState = ""
				c.reportStatus(true)
				if !c.ended {
					c.startRefresh(loopCtx)
				}
				if err := c.render(); err != nil {
					return Result{Action: ResultFallback}, err
				}
			case sigDetachClear, sigDetachKeep:
				c.keepResume = action == sigDetachKeep
				return Result{Action: ResultDetach}, nil
			}

		case <-pollTimer.C:
			if !c.ended {
				c.startRefresh(loopCtx)
			}
			resetPoll()

		case snap := <-c.snapCh:
			c.refreshInFlight = false
			c.applySnapshot(snap)
			c.reportStatus(false)
			if err := c.render(); err != nil {
				return Result{Action: ResultFallback}, err
			}
			resetPoll()

		case sr := <-c.sendCh:
			c.applySendResult(sr)
			c.reportStatus(false)
			if err := c.render(); err != nil {
				return Result{Action: ResultFallback}, err
			}
			if sr.err == nil && !c.ended {
				c.startRefresh(loopCtx)
			}
			resetPoll()

		case ir := <-c.interruptCh:
			c.applyInterruptResult(ir)
			c.reportStatus(false)
			if err := c.render(); err != nil {
				return Result{Action: ResultFallback}, err
			}
			if ir.err == nil && !c.ended {
				c.startRefresh(loopCtx)
			}

		case msg := <-inCh:
			if msg.err != nil {
				if errors.Is(msg.err, tern.ErrClosed) || errors.Is(msg.err, context.Canceled) {
					return Result{Action: ResultDetach}, nil
				}
				return Result{Action: ResultFallback}, msg.err
			}
			res, done, err := c.handleInput(loopCtx, msg.in)
			if done {
				return res, err
			}
			c.reportStatus(false)
			if err := c.render(); err != nil {
				return Result{Action: ResultFallback}, err
			}
		}
	}
}

func (c *client) currentPollInterval() time.Duration {
	if c.reconnecting {
		backoff := c.activePoll * time.Duration(1<<min(c.reconnectFails, 4))
		return min(backoff, maxReconnectDelay)
	}
	if !c.visible {
		return c.idlePoll
	}
	rs := c.snapshotRenderState()
	if rs.isWorking() || c.pendingPrompt != "" || c.sending {
		return c.activePoll
	}
	return c.idlePoll
}

func (c *client) startRefresh(ctx context.Context) {
	if c.refreshInFlight || c.ended {
		return
	}
	c.refreshInFlight = true
	// Request one extra turn beyond maxTurns so renderState accurately detects
	// when older history was trimmed beyond the bounded retained window.
	id, runID, limit := c.id, c.runID, min(c.maxTurns+1, 500)
	go func() {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		snap, err := c.opts.Backend.Snapshot(rctx, id, runID, limit)
		select {
		case c.snapCh <- snapMsg{snap: snap, err: err}:
		case <-ctx.Done():
		}
	}()
}

func (c *client) applySnapshot(msg snapMsg) {
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) {
			return
		}
		c.reconnecting = true
		c.reconnectFails++
		c.reconnectErr = "Reconnecting to managed Session…"
		return
	}
	c.reconnecting = false
	c.reconnectFails = 0
	c.reconnectErr = ""

	snap := msg.snap
	if !snap.Alive {
		c.ended = true
		c.nativeVerified = false
		c.closeRegistration()
		if snap.RunChanged {
			c.endReason = "Managed Session switched to a new run — press Ctrl+S a to switch or Ctrl+] to close"
		} else {
			c.endReason = "Managed Session exited — view-only (press Ctrl+] to close)"
		}
		c.needsTerminal = false
		return
	}
	if snap.Info.ID != "" && snap.Info.ID != c.id && snap.Info.RunID == c.runID && snap.Info.LaunchID == c.id && !snap.Info.Switched {
		// Same pinned run bound its first verified native ID after startup.
		c.rebindSession(snap.Info.ID)
	}
	c.nativeVerified = snap.Info.NativeVerified
	if snap.Info.Harness != "" {
		c.harness = snap.Info.Harness
	}
	if snap.Info.Format != "" {
		c.format = snap.Info.Format
	}
	if snap.Info.Dir != "" {
		c.dir = snap.Info.Dir
	}
	c.turns = snap.Turns
	c.liveStatus = snap.LiveStatus
	c.feedEvent = snap.FeedEvent
	c.readiness = snap.Readiness
	c.hasReadiness = snap.HasReadiness
	c.prompt = snap.Prompt

	if c.hasInterruptedSeq && c.hasReadiness {
		if c.readiness.InputSeq != c.lastInterruptedSeq ||
			(c.readiness.Runtime.Activity == state.Idle && feedPhaseInteractiveSendable(c.readiness.FeedPhase)) {
			c.hasInterruptedSeq = false
		}
	}

	if c.pendingPrompt != "" && c.shouldClearPendingPrompt() {
		c.pendingPrompt = ""
	}

	c.updateNeedsTerminal()
}

func (c *client) shouldClearPendingPrompt() bool {
	if latestUserMatches(c.turns, c.pendingPrompt) {
		return true
	}
	if !c.pendingSentAt.IsZero() {
		// Any user turn stamped at/after our send (e.g., normalized text or
		// concurrent client) supersedes the optimistic echo placeholder.
		for i := len(c.turns) - 1; i >= 0; i-- {
			if c.turns[i].Role == "user" {
				if !c.turns[i].Time.IsZero() && !c.turns[i].Time.Before(c.pendingSentAt.Add(-time.Second)) {
					return true
				}
				break
			}
		}
		if len(c.turns) > c.pendingTurnCount {
			return true
		}
		if c.hasReadiness && c.readiness.Runtime.Activity == state.Idle &&
			!c.readiness.Runtime.StoppedAt.IsZero() && !c.readiness.Runtime.StoppedAt.Before(c.pendingSentAt) {
			return true
		}
	}
	return false
}

func (c *client) updateNeedsTerminal() {
	c.needsTerminal = false
	c.terminalReason = ""
	if c.ended {
		return
	}
	if c.prompt != nil {
		c.needsTerminal = true
		c.terminalReason = "Harness permission prompt active — press Ctrl+T to answer in Terminal"
		return
	}
	if c.hasReadiness {
		r := c.readiness
		if r.NativePrompt || r.Runtime.PendingPermission || r.Runtime.Waiting != "" || r.FeedPhase == "waiting" {
			c.needsTerminal = true
			if r.Runtime.Waiting != "" {
				c.terminalReason = fmt.Sprintf("Harness waiting (%s) — press Ctrl+T to respond in Terminal", r.Runtime.Waiting)
			} else {
				c.terminalReason = "Harness waiting for native approval or input — press Ctrl+T for Terminal"
			}
			return
		}
	}
	if c.feedEvent != nil && c.feedEvent.Phase == "waiting" {
		c.needsTerminal = true
		c.terminalReason = "Harness waiting for interactive input — press Ctrl+T for Terminal"
	}
}

func (c *client) handleInput(ctx context.Context, in tern.Input) (Result, bool, error) {
	switch ev := in.(type) {
	case tern.Key:
		return c.handleKey(ctx, ev)
	case *tern.Resize:
		if ev.Cols > 0 {
			c.cols = ev.Cols
		}
		c.visible = ev.Visible
		return Result{}, false, nil
	case *tern.Visible:
		c.visible = ev.Visible
		if c.visible && !c.ended {
			c.startRefresh(ctx)
		}
		return Result{}, false, nil
	case *tern.Theme, *tern.Motion, *tern.Features, *tern.Checkout:
		return Result{}, false, nil
	case *tern.Focus:
		if ev.ID == composerEditorID && c.sf != nil {
			_ = c.sf.Focus(composerEditorID)
		}
		return Result{}, false, nil
	case *tern.Edit:
		if ev.ID == composerEditorID && !c.ended && !c.sending {
			c.editor.ApplyEdit(ev)
			c.clearNoticeOnEdit()
		}
		return Result{}, false, nil
	case *tern.Undo:
		if ev.ID == composerEditorID && !c.ended && !c.sending {
			c.editor.Undo()
			c.clearNoticeOnEdit()
		}
		return Result{}, false, nil
	case *tern.Send:
		if ev.ID == composerEditorID {
			c.submitPrompt(ctx, ev.Text)
		}
		return Result{}, false, nil
	case *tern.Gone:
		return c.handleGone(ctx, ev)
	case *tern.ErrorEvent:
		if strings.Contains(ev.Msg, "unknown surface") {
			return c.reopenAfterLoss()
		}
		c.notice = "Tern surface notice: " + cleanSingleLine(ev.Msg, 140)
		c.noticeTone = ui.ToneWarning
		return Result{}, false, nil
	case *tern.Action:
		switch ev.Act {
		case actSend:
			c.submitPrompt(ctx, c.editor.Text())
			return Result{}, false, nil
		case actTerminal:
			return c.runAction(ctx, "terminal")
		case actInterrupt:
			return c.runAction(ctx, "interrupt")
		case actPicker:
			return c.runAction(ctx, "picker")
		case actDetach:
			return c.runAction(ctx, "detach")
		}
		return Result{}, false, nil
	case *tern.Toggle, *tern.Change, *tern.Select, *tern.Activate:
		return Result{}, false, nil
	default:
		return Result{}, false, nil
	}
}

func (c *client) handleGone(_ context.Context, ev *tern.Gone) (Result, bool, error) {
	surfaceLost := false
	for _, id := range ev.IDs {
		if c.sf != nil && id == c.sf.ID() {
			surfaceLost = true
			continue
		}
		if key, ok := strings.CutPrefix(id, "main."); ok {
			c.evicted[key] = true
			delete(c.settled, key)
			delete(c.memoCache, key)
		}
	}
	if surfaceLost {
		return c.reopenAfterLoss()
	}
	return Result{}, false, nil
}

func (c *client) reopenAfterLoss() (Result, bool, error) {
	if c.reopenCount >= maxReopenAttempts {
		return Result{Action: ResultFallback}, true, errors.New("ternchat: surface lost repeatedly")
	}
	c.reopenCount++
	clear(c.evicted)
	if err := c.openSurface(false); err != nil {
		return Result{Action: ResultFallback}, true, err
	}
	if err := c.render(); err != nil {
		return Result{Action: ResultFallback}, true, err
	}
	_ = c.sf.Focus(composerEditorID)
	return Result{}, false, nil
}

func (c *client) handleKey(ctx context.Context, k tern.Key) (Result, bool, error) {
	if c.prefixActive {
		c.prefixActive = false
		if k.Is("a") {
			return c.runAction(ctx, "picker")
		}
		return Result{}, false, nil
	}

	switch {
	case k.Is("ctrl+]"):
		return c.runAction(ctx, "detach")
	case k.Is("ctrl+s"):
		c.prefixActive = true
		return Result{}, false, nil
	case k.Is("ctrl+t"):
		return c.runAction(ctx, "terminal")
	case k.Is("ctrl+c"):
		rs := c.snapshotRenderState()
		if !c.ended && rs.isWorking() {
			c.requestInterrupt(ctx)
			return Result{}, false, nil
		}
		if !c.editor.Empty() {
			c.editor.Clear()
			c.notice = "Draft cleared (Ctrl+] detaches without stopping the harness)"
			c.noticeTone = ui.ToneMuted
			return Result{}, false, nil
		}
		c.notice = "Press Ctrl+] to detach, Ctrl+T for Terminal, or Ctrl+S a to switch"
		c.noticeTone = ui.ToneMuted
		return Result{}, false, nil
	case k.Is("escape"):
		if c.notice != "" {
			c.notice = ""
			return Result{}, false, nil
		}
		return Result{}, false, nil
	case k.Is("enter"):
		if !c.ended {
			c.submitPrompt(ctx, c.editor.Text())
		}
		return Result{}, false, nil
	}

	if !c.ended && !c.sending {
		if c.editor.HandleKey(k) {
			c.clearNoticeOnEdit()
		}
	}
	return Result{}, false, nil
}

func (c *client) clearNoticeOnEdit() {
	if c.notice != "" && !c.sendUncertain {
		c.notice = ""
	}
}

const draftExitNotice = "Unsent draft: send or clear it before switching or detaching. Ctrl+C clears when idle."

func (c *client) runAction(ctx context.Context, act string) (Result, bool, error) {
	if (act == "detach" || act == "picker") && !c.editor.Empty() {
		c.notice = draftExitNotice
		c.noticeTone = ui.ToneWarning
		return Result{}, false, nil
	}
	switch act {
	case "detach":
		return Result{Action: ResultDetach}, true, nil
	case "interrupt":
		c.requestInterrupt(ctx)
		return Result{}, false, nil
	case "terminal":
		return c.switchToTerminal(ctx)
	case "picker":
		return c.openPicker(ctx)
	}
	return Result{}, false, nil
}

func (c *client) suspendForSubviewer() error {
	// Remove closes the surface past TSP credit limits (force flush + VerbClose)
	// so the pane is guaranteed to return to the terminal grid even when all
	// frame credits are in flight. Drain briefly while the TSP reader is still
	// active so late Ack/Gone APC replies never leak into broker.Attach or picker.
	if c.sf != nil && !c.sf.Closed() {
		_ = c.sf.Remove()
	}
	if c.opts.PauseTTY != nil {
		drain := c.opts.SubviewerDrain
		if drain == 0 {
			drain = tern.DrainDelay
		}
		if drain > 0 {
			time.Sleep(drain)
		}
		if err := c.opts.PauseTTY(); err != nil {
			_ = c.openSurface(false)
			return err
		}
	}
	return nil
}

func (c *client) switchToTerminal(ctx context.Context) (Result, bool, error) {
	if c.ended {
		c.notice = "Session has ended; terminal view is unavailable"
		c.noticeTone = ui.ToneMuted
		return Result{}, false, nil
	}
	if c.opts.SwitchTerminal == nil {
		c.notice = "Terminal switch unavailable in this context"
		c.noticeTone = ui.ToneWarning
		return Result{}, false, nil
	}

	if err := c.suspendForSubviewer(); err != nil {
		return Result{Action: ResultFallback}, true, err
	}

	next, termErr := c.opts.SwitchTerminal(ctx, c.id)

	// Terminal can return a picker choice. Replacing this viewer would
	// discard its private composer, unlike returning to the same chat.
	switchRequested := next.RunID != "" && (next.RunID != c.runID || next.ID != c.id)
	if switchRequested && c.editor.Empty() {
		c.closeRegistration()
		return Result{Action: ResultSwitchSession, NextSession: next}, true, nil
	}

	if c.opts.ResumeTTY != nil {
		if err := c.opts.ResumeTTY(); err != nil {
			return Result{Action: ResultFallback}, true, err
		}
	}

	// Verify whether the pinned run survived the terminal interaction.
	info, err := c.opts.Backend.Lookup(ctx, c.id, c.runID)
	if err != nil {
		c.ended = true
		c.nativeVerified = false
		c.closeRegistration()
		if errors.Is(err, service.ErrManagedChanged) || errors.Is(err, service.ErrRunChanged) {
			c.endReason = "Managed Session switched via /new while in Terminal — local draft preserved (press Ctrl+S a to switch or Ctrl+] to close)"
		} else {
			c.endReason = "Managed Session exited while in Terminal — local draft preserved (press Ctrl+] to close)"
		}
		if openErr := c.openSurface(false); openErr != nil {
			return Result{Action: ResultFallback}, true, openErr
		}
		_ = c.sf.Focus(composerEditorID)
		c.lastOSCState = ""
		c.reportStatus(true)
		return Result{}, false, nil
	}
	if info.ID != "" && info.ID != c.id && info.RunID == c.runID && info.LaunchID == c.id && !info.Switched {
		c.rebindSession(info.ID)
	}
	c.nativeVerified = info.NativeVerified

	if termErr == nil {
		// On clean return from this client's own Ctrl+T session, snapshot
		// InputSeq ONLY when verified idle, PTYReady, and free of any draft
		// or native prompt so non-turn terminal actions (e.g. trust prompts,
		// /model) do not permanently wedge sending.
		if ready, prompt, rErr := c.opts.Backend.Readiness(ctx, c.id, c.runID); rErr == nil {
			c.readiness = ready
			c.hasReadiness = true
			c.prompt = prompt
			c.updateNeedsTerminal()
			if ready.RunID == c.runID && ready.PTYReady && !ready.UnsubmittedDraft && !ready.NativePrompt &&
				prompt == nil && ready.Runtime.State == state.Live && ready.Runtime.Activity == state.Idle &&
				ready.Runtime.Waiting == "" && !ready.Runtime.PendingPermission &&
				feedPhaseInteractiveSendable(ready.FeedPhase) {
				c.lastConfirmedSeq = ready.InputSeq
				c.hasConfirmedSeq = true
			}
		}
	}

	if err := c.openSurface(false); err != nil {
		return Result{Action: ResultFallback}, true, err
	}
	_ = c.sf.Focus(composerEditorID)
	c.sendUncertain = false
	c.lastOSCState = ""
	c.reportStatus(true)
	if switchRequested {
		c.notice = draftExitNotice
		c.noticeTone = ui.ToneWarning
	} else if termErr != nil {
		c.notice = "Returned from Terminal: " + cleanSingleLine(termErr.Error(), 120)
		c.noticeTone = ui.ToneWarning
	} else {
		c.notice = "Returned from Terminal — local draft preserved"
		c.noticeTone = ui.ToneInfo
	}
	c.startRefresh(ctx)
	return Result{}, false, nil
}

func (c *client) openPicker(ctx context.Context) (Result, bool, error) {
	if c.opts.Picker == nil {
		c.notice = "Session picker unavailable"
		c.noticeTone = ui.ToneWarning
		return Result{}, false, nil
	}

	if err := c.suspendForSubviewer(); err != nil {
		return Result{Action: ResultFallback}, true, err
	}

	selected, pickErr := c.opts.Picker.PickViewer()

	if selected.RunID != "" && (selected.RunID != c.runID || selected.ID != c.id) {
		c.closeRegistration()
		return Result{Action: ResultSwitchSession, NextSession: selected}, true, nil
	}

	if c.opts.ResumeTTY != nil {
		if err := c.opts.ResumeTTY(); err != nil {
			return Result{Action: ResultFallback}, true, err
		}
	}
	if err := c.openSurface(false); err != nil {
		return Result{Action: ResultFallback}, true, err
	}
	_ = c.sf.Focus(composerEditorID)
	c.lastOSCState = ""
	c.reportStatus(true)
	if pickErr != nil && !errors.Is(pickErr, context.Canceled) {
		c.notice = "Picker: " + cleanSingleLine(pickErr.Error(), 120)
		c.noticeTone = ui.ToneWarning
	}
	c.startRefresh(ctx)
	return Result{}, false, nil
}

func (c *client) submitPrompt(ctx context.Context, raw string) {
	if c.sending {
		// Single-flight send prevents accidental double sends on rapid Enter/Send.
		return
	}
	if c.ended {
		c.notice = "Session ended; cannot send"
		c.noticeTone = ui.ToneMuted
		return
	}
	if c.sendUncertain {
		c.notice = "Previous send was unconfirmed — open Terminal (Ctrl+T) to check before sending again"
		c.noticeTone = ui.ToneWarning
		return
	}

	clean, reason := validateComposerPrompt(raw)
	if reason != "" {
		if reason != "Empty prompt" {
			c.notice = reason
			c.noticeTone = ui.ToneWarning
		}
		return
	}

	c.sending = true
	c.notice = ""
	id, runID := c.id, c.runID
	hasSeq, lastSeq := c.hasConfirmedSeq, c.lastConfirmedSeq
	feedEv := c.feedEvent

	go func() {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ready, prompt, err := c.opts.Backend.Readiness(sctx, id, runID)
		if err != nil {
			c.emitSendResult(ctx, sendResultMsg{submittedRaw: raw, submittedText: clean, err: err})
			return
		}
		if err := checkGuardedSendReady(ready, prompt, feedEv, runID, hasSeq, lastSeq); err != nil {
			c.emitSendResult(ctx, sendResultMsg{submittedRaw: raw, submittedText: clean, err: err})
			return
		}
		seq, err := c.opts.Backend.SendReady(sctx, id, runID, clean, ready.InputSeq)
		c.emitSendResult(ctx, sendResultMsg{
			submittedRaw:  raw,
			submittedText: clean,
			seq:           seq,
			err:           err,
		})
	}()
}

func (c *client) emitSendResult(ctx context.Context, res sendResultMsg) {
	select {
	case c.sendCh <- res:
	case <-ctx.Done():
	}
}

func feedPhaseInteractiveSendable(phase string) bool {
	return phase == "" || phase == "idle" || phase == "error"
}

func hasUnconfirmedInput(ready service.ACPReadiness, feed *FeedEvent, hasConfirmedSeq bool, lastConfirmedSeq uint64) bool {
	if ready.LastInputAt.IsZero() {
		return false
	}
	if hasConfirmedSeq && ready.InputSeq == lastConfirmedSeq {
		return false
	}
	rt := ready.Runtime
	if !rt.StoppedAt.IsZero() && !rt.StoppedAt.Before(ready.LastInputAt) {
		return false
	}
	if rt.Done && !rt.TerminalAt.IsZero() && !rt.TerminalAt.Before(ready.LastInputAt) {
		return false
	}
	if feed != nil && (feed.Phase == "idle" || feed.Phase == "error") && feed.At > 0 && !time.UnixMilli(feed.At).Before(ready.LastInputAt) {
		return false
	}
	return true
}

func checkGuardedSendReady(ready service.ACPReadiness, prompt *service.SessionPrompt, feed *FeedEvent, runID string, hasConfirmedSeq bool, lastConfirmedSeq uint64) error {
	if ready.RunID != runID {
		return service.ErrManagedChanged
	}
	rt := ready.Runtime
	if rt.State != state.Live {
		return service.ErrManagedChanged
	}
	if prompt != nil || ready.NativePrompt || rt.Waiting != "" || rt.PendingPermission || ready.FeedPhase == "waiting" {
		return fmt.Errorf("%w: harness needs native terminal input (press Ctrl+T)", service.ErrNotReady)
	}
	if rt.Activity != state.Idle {
		return fmt.Errorf("%w: harness is busy", service.ErrNotReady)
	}
	if !feedPhaseInteractiveSendable(ready.FeedPhase) {
		return fmt.Errorf("%w: harness feed reports %s", service.ErrNotReady, ready.FeedPhase)
	}
	if !ready.PTYReady {
		return fmt.Errorf("%w: harness PTY is still initializing", service.ErrNotReady)
	}
	if ready.UnsubmittedDraft {
		return fmt.Errorf("%w: another terminal has an unsent draft in the shared PTY", service.ErrNotReady)
	}
	if hasUnconfirmedInput(ready, feed, hasConfirmedSeq, lastConfirmedSeq) {
		return fmt.Errorf("%w: unconfirmed input from another terminal (press Ctrl+T to inspect and return)", service.ErrNotReady)
	}
	return nil
}

func (c *client) applySendResult(sr sendResultMsg) {
	c.sending = false
	if sr.err == nil {
		c.lastConfirmedSeq = sr.seq
		c.hasConfirmedSeq = true
		c.hasInterruptedSeq = false
		c.sendUncertain = false
		c.pendingPrompt = sr.submittedText
		c.pendingTurnCount = len(c.turns)
		c.pendingSentAt = time.Now()
		c.notice = ""
		if c.editor.Text() == sr.submittedRaw {
			c.editor.Clear()
		}
		return
	}
	switch {
	case errors.Is(sr.err, service.ErrNotReady), errors.Is(sr.err, broker.ErrNotReady):
		// Guaranteed zero bytes written to PTY — preserve local draft intact.
		c.notice = "Not sent (draft preserved): " + cleanSingleLine(sr.err.Error(), 140)
		c.noticeTone = ui.ToneWarning
	case errors.Is(sr.err, mux.ErrTextStaged), errors.Is(sr.err, broker.ErrStaged), service.IsDeliveryUnknown(sr.err):
		// Ambiguous delivery — never retry automatically!
		c.sendUncertain = true
		if c.editor.Text() == sr.submittedRaw {
			c.editor.Clear()
		}
		c.notice = "Delivery unconfirmed — open Terminal (Ctrl+T) to verify before sending again"
		c.noticeTone = ui.ToneWarning
	case errors.Is(sr.err, service.ErrManagedChanged), errors.Is(sr.err, service.ErrRunChanged):
		c.ended = true
		c.nativeVerified = false
		c.closeRegistration()
		c.endReason = "Managed run changed or ended — draft preserved"
		c.noticeTone = ui.ToneError
	default:
		c.notice = "Send failed (draft preserved): " + cleanSingleLine(sr.err.Error(), 140)
		c.noticeTone = ui.ToneError
	}
}

func (c *client) requestInterrupt(ctx context.Context) {
	if c.ended || c.interrupting {
		return
	}
	if c.hasInterruptedSeq && c.hasReadiness && c.readiness.InputSeq == c.lastInterruptedSeq {
		c.notice = "Interrupt already sent — waiting for harness to stop (press Ctrl+T for Terminal)"
		c.noticeTone = ui.ToneInfo
		return
	}
	c.interrupting = true
	id, runID := c.id, c.runID
	go func() {
		ictx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		ready, prompt, err := c.opts.Backend.Readiness(ictx, id, runID)
		if err != nil {
			c.emitInterruptResult(ctx, interruptResultMsg{err: err})
			return
		}
		if ready.RunID != runID || !ready.PTYReady {
			c.emitInterruptResult(ctx, interruptResultMsg{err: service.ErrNotReady})
			return
		}
		if prompt != nil || ready.NativePrompt || ready.Runtime.Waiting != "" || ready.Runtime.PendingPermission {
			c.emitInterruptResult(ctx, interruptResultMsg{err: fmt.Errorf("%w: answer prompt in Terminal (Ctrl+T)", service.ErrNotReady)})
			return
		}
		working := ready.Runtime.Activity == state.Working || ready.FeedPhase == "working" || ready.FeedPhase == "tool"
		if !working {
			c.emitInterruptResult(ctx, interruptResultMsg{err: fmt.Errorf("%w: harness is not currently working", service.ErrNotReady)})
			return
		}
		seq, err := c.opts.Backend.InterruptReady(ictx, id, runID, ready.InputSeq)
		c.emitInterruptResult(ctx, interruptResultMsg{seq: seq, err: err})
	}()
}

func (c *client) emitInterruptResult(ctx context.Context, res interruptResultMsg) {
	select {
	case c.interruptCh <- res:
	case <-ctx.Done():
	}
}

func (c *client) applyInterruptResult(ir interruptResultMsg) {
	c.interrupting = false
	if ir.err == nil {
		c.lastConfirmedSeq = ir.seq
		c.hasConfirmedSeq = true
		c.lastInterruptedSeq = ir.seq
		c.hasInterruptedSeq = true
		c.notice = "Interrupt sent to harness"
		c.noticeTone = ui.ToneInfo
		return
	}
	if errors.Is(ir.err, service.ErrManagedChanged) || errors.Is(ir.err, service.ErrRunChanged) {
		c.ended = true
		c.nativeVerified = false
		c.closeRegistration()
		c.endReason = "Managed run changed or ended — draft preserved"
		c.noticeTone = ui.ToneError
		return
	}
	c.notice = "Interrupt refused: " + cleanSingleLine(ir.err.Error(), 120)
	c.noticeTone = ui.ToneWarning
}

func (c *client) snapshotRenderState() renderState {
	return renderState{
		SessionID:        c.id,
		RunID:            c.runID,
		Harness:          c.harness,
		Format:           c.format,
		Dir:              c.dir,
		Model:            c.model,
		Caps:             c.sess.Caps(),
		Cols:             c.cols,
		MaxTurns:         c.maxTurns,
		Now:              time.Now(),
		Turns:            c.turns,
		LiveStatus:       c.liveStatus,
		FeedEvent:        c.feedEvent,
		Readiness:        c.readiness,
		HasReadiness:     c.hasReadiness,
		HasConfirmedSeq:  c.hasConfirmedSeq,
		LastConfirmedSeq: c.lastConfirmedSeq,
		Prompt:           c.prompt,
		Ended:            c.ended,
		EndReason:        c.endReason,
		Reconnecting:     c.reconnecting,
		ReconnectErr:     c.reconnectErr,
		Editor:           c.editor,
		Sending:          c.sending,
		SendUncertain:    c.sendUncertain,
		Notice:           c.notice,
		NoticeTone:       c.noticeTone,
		NeedsTerminal:    c.needsTerminal,
		TerminalReason:   c.terminalReason,
		PendingPrompt:    c.pendingPrompt,
		PrefixActive:     c.prefixActive,
		CanSwitchTerm:    c.opts.SwitchTerminal != nil,
		EvictedKeys:      c.evicted,
		MemoCache:        c.memoCache,
	}
}

func (c *client) render() error {
	if c.sf == nil || c.sf.Closed() {
		return nil
	}
	rs := c.snapshotRenderState()
	built := rs.build()
	if built.ActiveModel != "" {
		c.model = built.ActiveModel
	}
	for k := range c.settled {
		if !built.ActiveKeys[k] {
			delete(c.settled, k)
		}
	}
	if err := c.sf.Render(built.View); err != nil {
		if errors.Is(err, tern.ErrClosed) {
			// Surface was closed asynchronously by an incoming Gone event still
			// queued on inCh; let handleGone reopen it cleanly on the next turn.
			return nil
		}
		return err
	}
	if c.sess.Caps().HasFeature(tern.TermFeatureSettle) {
		var settleOps []tern.Op
		for _, key := range built.SettleKeys {
			if !c.settled[key] {
				c.settled[key] = true
				settleOps = append(settleOps, tern.OpSettle("main."+key))
			}
		}
		if len(settleOps) > 0 {
			if err := c.sf.Send(settleOps...); err != nil {
				if errors.Is(err, tern.ErrClosed) {
					return nil
				}
				return err
			}
		}
	}
	return nil
}

func (c *client) reportStatus(force bool) {
	if c.opts.StatusReport == nil {
		return
	}
	var st string
	switch {
	case c.ended:
		st = "done"
	case c.needsTerminal:
		st = "blocked"
	case c.feedEvent != nil && c.feedEvent.Phase == "error":
		st = "error"
	case c.hasReadiness && c.readiness.FeedPhase == "error":
		st = "error"
	case func() bool { rs := c.snapshotRenderState(); return rs.isWorking() }():
		st = "working"
	case c.hasReadiness:
		st = "idle"
	}
	// A provisional Session can acquire its native identity while idle.
	var resumeID string
	if c.nativeVerified && !c.ended {
		resumeID = c.id
	}
	if force || st != c.lastOSCState || resumeID != c.lastResumeID {
		c.lastOSCState, c.lastResumeID = st, resumeID
		c.opts.StatusReport(st, resumeID != "", force, c.ended)
	}
}
