package acp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/state"
)

const (
	echoTimeout       = 30 * time.Second
	completionTimeout = 30 * time.Second
	cancelTimeout     = 15 * time.Second
)

type message struct {
	role, text string
	at         time.Time
}

type history struct {
	cursor   string
	messages []message
	lastRole string
}

// Drain forward pages, never a newest-N tail. Keep tool positions for the
// completion check but don't expose tool data, thoughts, or screen output.
func (b *bridge) history(ctx context.Context, after string) (history, error) {
	var h history
	for {
		page, err := b.svc.ReadHistoryPage(ctx, b.id, after, 500)
		if err != nil || page.SessionID != b.id || page.Reset || page.Cursor == "" || page.More && page.Cursor == after {
			return history{}, errors.New("Session history unavailable or changed")
		}
		for _, t := range page.Turns {
			switch t.Role {
			case "user", "assistant", "error":
				if t.Role == "assistant" && strings.TrimSpace(t.Text) == "" {
					continue
				}
				h.messages = append(h.messages, message{t.Role, t.Text, t.Time})
			case "trace":
			default:
				continue
			}
			h.lastRole = t.Role
		}
		if !page.More {
			h.cursor = page.Cursor
			return h, nil
		}
		after = page.Cursor
	}
}

type prompt struct {
	id            json.RawMessage
	text          string
	started       time.Time
	previous      time.Time
	sentSeq       uint64
	seen          []message
	candidate     string
	file          os.FileInfo
	cancelling    bool
	cancelAt      time.Time
	cancelSignal  time.Time
	cancelSeq     uint64
	awaitComplete bool
}

func needsNativeInput(ready service.ACPReadiness) bool {
	rt := ready.Runtime
	return rt.Waiting != "" || rt.PendingPermission || ready.NativePrompt || ready.FeedPhase == "waiting"
}

func readyIdle(ready service.ACPReadiness) bool {
	return ready.Runtime.Activity == state.Idle && (ready.FeedPhase == "" || ready.FeedPhase == "idle")
}

func (b *bridge) submit(ctx context.Context, id json.RawMessage, text string) error {
	after := b.cursor
	if after == "" {
		after = "0"
	}
	h, err := b.history(ctx, after)
	if err != nil {
		return b.fail(id, err.Error())
	}
	if b.cursor != "" && len(h.messages) != 0 {
		return b.fail(id, "Session changed outside this connection")
	}
	ready, err := b.svc.ACPReadiness(ctx, b.id, b.run)
	if err != nil || ready.RunID != b.run {
		return b.fail(id, "Managed run changed")
	}
	if !sameCanonicalDir(ready.Dir, b.cwd) {
		return b.fail(id, "Session project directory changed")
	}
	if !ready.HistoryReady {
		return b.fail(id, "Session history unavailable")
	}
	rt := ready.Runtime
	if rt.Activity != state.Idle || needsNativeInput(ready) {
		return b.reject(id, -32000, "Session busy or waiting for native input")
	}
	if ready.FeedPhase != "" && ready.FeedPhase != "idle" {
		return b.reject(id, -32000, "Session harness is not idle")
	}
	if !ready.PTYReady {
		return b.reject(id, -32000, "Session PTY is not ready for input")
	}
	if ready.UnsubmittedDraft {
		return b.reject(id, -32000, "Session PTY has an existing draft")
	}
	if !ready.LastInputAt.IsZero() && !(b.hasConfirmedSeq && ready.InputSeq == b.lastConfirmedSeq) {
		completed := (!rt.StoppedAt.IsZero() && !rt.StoppedAt.Before(ready.LastInputAt)) ||
			(rt.Done && !rt.TerminalAt.IsZero() && !rt.TerminalAt.Before(ready.LastInputAt))
		if !completed {
			return b.reject(id, -32000, "Recent concurrent input in Session PTY is not yet completed")
		}
	}
	v, ok := b.inspect(ctx)
	if !ok || v.RunID != b.run {
		return b.fail(id, "Managed run changed")
	}
	if v.Prompt != nil {
		return b.reject(id, -32000, "Session busy or waiting for native input")
	}
	seq, err := b.svc.SendACPReady(caller.Stdio(ctx, "acp"), b.id, b.run, text, ready.InputSeq)
	if err != nil {
		if errors.Is(err, service.ErrNotReady) {
			return b.reject(id, -32000, "Session PTY is not ready or received concurrent input")
		}
		return b.fail(id, "Prompt delivery unconfirmed")
	}
	b.cursor = h.cursor
	b.active = &prompt{id: id, text: text, started: time.Now(), previous: rt.SignalAt, sentSeq: seq}
	return nil
}

// Reconcile from the immutable pre-send cursor. Tools can be updated in
// place, so committing a temporary page cursor while working is unsafe.
// Only a single matching user turn followed by assistant text belongs to us.
func (b *bridge) reconcile(ctx context.Context) (history, error) {
	p := b.active
	h, err := b.history(ctx, b.cursor)
	if err != nil {
		return history{}, err
	}
	echo := -1
	for i, m := range h.messages {
		switch m.role {
		case "user":
			if echo >= 0 || m.text != p.text {
				return history{}, errors.New("Conflicting user input")
			}
			echo = i
		case "error":
			if echo >= 0 && m.text != "" {
				return history{}, errors.New("Harness error: " + m.text)
			}
			return history{}, errors.New("Harness reported a turn error")
		}
	}
	if echo < 0 {
		h.messages = nil
	} else {
		h.messages = h.messages[echo:]
	}
	if len(h.messages) < len(p.seen) || !slices.Equal(p.seen, h.messages[:len(p.seen)]) {
		return history{}, errors.New("Prompt history was rewritten")
	}
	return h, nil
}

func (b *bridge) emitUnseen(p *prompt, h history) error {
	for _, m := range h.messages[len(p.seen):] {
		if m.role == "assistant" {
			if err := b.update(m); err != nil {
				return err
			}
		}
	}
	p.seen = h.messages
	return nil
}

func freshTurnStop(rt state.Runtime, previous time.Time) bool {
	if !rt.SignalAt.After(previous) {
		return false
	}
	if !rt.StoppedAt.IsZero() && rt.StoppedAt.After(previous) {
		return true
	}
	return rt.Done && (rt.TerminalAt.IsZero() || rt.TerminalAt.After(previous))
}

func isTurnCompleted(ready service.ACPReadiness, p *prompt, h history) bool {
	rt := ready.Runtime
	if !readyIdle(ready) || !freshTurnStop(rt, p.previous) {
		return false
	}
	return h.lastRole == "assistant" && len(h.messages) > 1 && !rt.SignalAt.Before(h.messages[len(h.messages)-1].at)
}

func isCancelStopped(ready service.ACPReadiness, p *prompt, h history) bool {
	rt := ready.Runtime
	if !readyIdle(ready) || len(h.messages) == 0 || !freshTurnStop(rt, p.previous) || rt.SignalAt.Before(p.cancelSignal) || rt.SignalAt.Before(h.messages[0].at) {
		return false
	}
	if !rt.StoppedAt.IsZero() && !rt.StoppedAt.Before(p.cancelSignal) {
		return true
	}
	return rt.Done && (rt.TerminalAt.IsZero() || !rt.TerminalAt.Before(p.cancelSignal))
}

func (b *bridge) finishTurn(p *prompt, cursor string, seq uint64, confirmSeq bool, stopReason string) error {
	b.active, b.cursor = nil, cursor
	if confirmSeq {
		b.lastConfirmedSeq, b.hasConfirmedSeq = seq, true
	} else {
		b.hasConfirmedSeq = false
	}
	return b.result(p.id, map[string]string{"stopReason": stopReason})
}

func (b *bridge) poll(ctx context.Context) error {
	p := b.active
	ready, err := b.svc.ACPReadiness(ctx, b.id, b.run)
	if err != nil || ready.RunID != b.run || !sameCanonicalDir(ready.Dir, b.cwd) {
		return b.fail(p.id, "Managed run changed")
	}
	rt := ready.Runtime
	if needsNativeInput(ready) {
		return b.fail(p.id, "Session needs native input")
	}
	if rt.Failed && rt.SignalAt.After(p.previous) {
		return b.fail(p.id, "Harness reported failure")
	}
	if p.cancelling && ready.InputSeq != p.cancelSeq {
		return b.fail(p.id, "Concurrent input arrived during cancel")
	}
	if p.awaitComplete && ready.InputSeq != p.sentSeq {
		return b.fail(p.id, "Concurrent input arrived before turn stabilized")
	}
	// Skip full prefix validation on unchanged working journals. Always
	// reconcile again on cancel, terminal state or an expired echo deadline.
	if !p.cancelling && !p.awaitComplete && rt.Activity == state.Working &&
		(len(p.seen) > 0 || time.Since(p.started) < echoTimeout) && ready.File != nil && p.file != nil &&
		os.SameFile(ready.File, p.file) && ready.File.Size() == p.file.Size() && ready.File.ModTime().Equal(p.file.ModTime()) {
		p.candidate = ""
		return nil
	}
	p.file = ready.File
	h, err := b.reconcile(ctx)
	if err != nil {
		return b.fail(p.id, err.Error())
	}
	if v, ok := b.inspect(ctx); !ok || v.RunID != b.run {
		return b.fail(p.id, "Managed run changed during read")
	}
	if err := b.emitUnseen(p, h); err != nil {
		return err
	}
	if p.awaitComplete {
		if isTurnCompleted(ready, p, h) {
			if p.candidate == h.cursor {
				return b.finishTurn(p, h.cursor, p.sentSeq, true, "end_turn")
			}
			p.candidate = h.cursor
			return nil
		}
		if rt.Activity == state.Working {
			return b.fail(p.id, "Turn resumed after cancel refusal")
		}
		if time.Since(p.cancelAt) >= cancelTimeout {
			return b.fail(p.id, "Turn did not stabilize after cancel refusal")
		}
		p.candidate = ""
		return nil
	}
	if p.cancelling {
		if isCancelStopped(ready, p, h) {
			if p.candidate == h.cursor {
				if h.lastRole == "assistant" {
					return b.fail(p.id, "Cancel outcome uncertain after assistant output")
				}
				return b.finishTurn(p, h.cursor, p.cancelSeq, true, "cancelled")
			}
			p.candidate = h.cursor
			return nil
		}
		p.candidate = ""
		if time.Since(p.cancelAt) >= cancelTimeout {
			return b.fail(p.id, "Cancel was not confirmed before timeout")
		}
		return nil
	}
	if len(p.seen) == 0 && time.Since(p.started) >= echoTimeout {
		return b.fail(p.id, "No matching user echo")
	}
	// Idle can be inferred from age or belong to the preceding turn. Require
	// a new native stop and a stable read after seeing it: the journal and
	// runtime are separate observations and can converge at different times.
	if isTurnCompleted(ready, p, h) {
		if p.candidate == h.cursor {
			return b.finishTurn(p, h.cursor, p.sentSeq, ready.InputSeq == p.sentSeq, "end_turn")
		}
		p.candidate = h.cursor
	} else {
		p.candidate = ""
		if rt.Activity != state.Working && time.Since(p.started) >= completionTimeout && time.Since(rt.SignalAt) >= completionTimeout {
			return b.fail(p.id, "No confirmed turn completion")
		}
	}
	return nil
}

func (b *bridge) cancel(ctx context.Context) error {
	p := b.active
	h, histErr := b.reconcile(ctx)
	ready, runtimeErr := b.svc.ACPReadiness(ctx, b.id, b.run)
	v, ok := b.inspect(ctx)
	if runtimeErr != nil || !ok || v.RunID != b.run || ready.RunID != b.run || !sameCanonicalDir(ready.Dir, b.cwd) {
		return b.fail(p.id, "Managed run changed; cancel not applied")
	}
	if histErr != nil {
		return b.fail(p.id, histErr.Error())
	}
	if err := b.emitUnseen(p, h); err != nil {
		return err
	}
	rt := ready.Runtime
	if needsNativeInput(ready) || v.Prompt != nil {
		return b.fail(p.id, "Session needs native input; cancel refused")
	}
	if rt.Failed && rt.SignalAt.After(p.previous) {
		return b.fail(p.id, "Harness reported failure")
	}
	if isTurnCompleted(ready, p, h) {
		if ready.InputSeq != p.sentSeq {
			return b.fail(p.id, "Another writer used the Session; cancel refused")
		}
		if p.candidate == h.cursor {
			return b.finishTurn(p, h.cursor, p.sentSeq, true, "end_turn")
		}
		p.candidate = h.cursor
		p.awaitComplete = true
		p.cancelAt = time.Now()
		return nil
	}
	if ready.InputSeq != p.sentSeq {
		return b.fail(p.id, "Another writer used the Session; cancel refused")
	}
	// Interrupt affects every viewer. Recheck exact echo, verified live working
	// signal, PTY readiness and the pinned run; never interrupt unrelated work
	// or claim cancelled before confirmed termination of this turn.
	if !v.Capabilities.Interrupt || !ready.PTYReady || len(h.messages) == 0 || h.lastRole == "assistant" ||
		rt.Activity != state.Working || !rt.SignalAt.After(p.previous) || rt.SignalAt.Before(h.messages[0].at) || rt.Done {
		return b.fail(p.id, "Active turn could not be safely cancelled")
	}
	seq, err := b.svc.InterruptACPReady(caller.Stdio(ctx, "acp"), b.id, b.run, p.sentSeq)
	if err != nil {
		return b.fail(p.id, "Cancel interrupt was not confirmed")
	}
	p.cancelling = true
	p.cancelAt = time.Now()
	p.cancelSignal = rt.SignalAt
	p.cancelSeq = seq
	p.candidate = ""
	return nil
}
