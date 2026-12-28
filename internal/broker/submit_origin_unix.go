//go:build darwin || linux

package broker

import (
	"bytes"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/messageorigin"
)

type originEventKind uint8

const (
	originEventNativeSubmit originEventKind = iota + 1
	originEventSend
)

// pendingOriginEvent carries only opaque metadata (never raw keystrokes or
// message text) from the supervisor lock path to the background recorder.
type pendingOriginEvent struct {
	kind         originEventKind
	sessionID    string
	runID        string
	switched     bool
	needsObserve bool
	origin       string
	digest       string
	sentAt       time.Time
	deliveredAt  time.Time
}

// interactiveSubmitTracker classifies whether a single unambiguous physical
// terminal viewer submitted interactive content with an unescaped Enter key.
//
// It never logs keystrokes, never stores prompt text, and allocates zero heap
// memory on the hot path. Any ambiguity (multiple clients, non-physical viewer,
// machine-staged draft, control-only input, slash command, or multi-CR batch)
// fails closed without emitting a submit marker.
type interactiveSubmitTracker struct {
	actorID          string
	hasContent       bool
	sawFirstNonSpace bool
	startsWithSlash  bool
	tainted          bool
	inPaste          bool
	pasteEndMatch    int
	inOSC            bool
	oscEsc           bool
	prevBackslash    bool
	prevEsc          bool
	escBuf           [64]byte
	escLen           int
}

func (t *interactiveSubmitTracker) resetDraft() {
	t.actorID = ""
	t.hasContent = false
	t.sawFirstNonSpace = false
	t.startsWithSlash = false
	t.tainted = false
	t.inPaste = false
	t.pasteEndMatch = 0
	t.inOSC = false
	t.oscEsc = false
	t.prevBackslash = false
	t.prevEsc = false
	t.escLen = 0
}

// onMachineInput runs on AX programmatic PTY writes (broker.Send / SendReady /
// InterruptReady). Staged machine bytes taint the draft; completed submit or
// interrupt clears the draft so subsequent clean human entry can be tracked.
func (t *interactiveSubmitTracker) onMachineInput(submittedOrCancelled bool) {
	if submittedOrCancelled {
		t.resetDraft()
		return
	}
	t.tainted = true
	t.prevBackslash = false
	t.prevEsc = false
}

// onPasteAbort runs when a viewer disconnects mid-paste.
func (t *interactiveSubmitTracker) onPasteAbort() {
	t.inPaste = false
	t.pasteEndMatch = 0
	t.tainted = true
}

// onAmbiguousWrite runs when a non-physical viewer (e.g. web/relay open) or
// an ambiguous multi-client viewer writes bytes to the PTY. It taints any
// unfinished draft; if the ambiguous write itself ends with a clean submit or
// Ctrl-C, the draft resets so later single-client human typing is unaffected.
func (t *interactiveSubmitTracker) onAmbiguousWrite(data []byte) {
	if len(data) == 0 {
		return
	}
	t.tainted = true
	submits, afterSubmit, cancelled := t.scan(data, false)
	if cancelled || (submits > 0 && !afterSubmit && !t.inPaste && !t.inOSC) {
		t.resetDraft()
	}
}

// feedPhysicalUser feeds user bytes from one verified, unambiguous physical
// TTY viewer and reports whether those bytes completed one clean interactive
// prompt submission.
func (t *interactiveSubmitTracker) feedPhysicalUser(actorID string, data []byte, flushEsc bool) bool {
	if len(data) == 0 || actorID == "" {
		return false
	}
	if t.actorID != "" && t.actorID != actorID {
		t.tainted = true
	} else if t.actorID == "" {
		t.actorID = actorID
	}
	submits, afterSubmit, cancelled := t.scan(data, flushEsc)
	if cancelled {
		t.resetDraft()
		return false
	}
	if submits == 0 {
		return false
	}
	ok := submits == 1 && !afterSubmit && t.hasContent && !t.startsWithSlash && !t.tainted && !t.inPaste && !t.inOSC
	t.resetDraft()
	return ok
}

func (t *interactiveSubmitTracker) notePrintableByte(b byte) {
	if b >= 0x20 && b != 0x7f {
		t.hasContent = true
		if !t.sawFirstNonSpace && b != ' ' {
			t.sawFirstNonSpace = true
			if b == '/' {
				t.startsWithSlash = true
			}
		}
	}
}

func (t *interactiveSubmitTracker) notePasteByte(b byte) {
	t.notePrintableByte(b)
	t.prevBackslash = b == '\\'
	t.prevEsc = b == 0x1b
}

func (t *interactiveSubmitTracker) scan(data []byte, flushEsc bool) (submits int, afterSubmit bool, cancelled bool) {
	markAfter := func() {
		if submits > 0 {
			afterSubmit = true
		}
	}
	var feedByte func(b byte)
	feedByte = func(b byte) {
		if t.inPaste {
			if b == pasteEndBytes[t.pasteEndMatch] {
				t.pasteEndMatch++
				if t.pasteEndMatch == len(pasteEndBytes) {
					t.inPaste = false
					t.pasteEndMatch = 0
				}
				return
			}
			// Any previously buffered prefix of pasteEndBytes was literal paste text.
			for i := 0; i < t.pasteEndMatch; i++ {
				t.notePasteByte(pasteEndBytes[i])
			}
			t.pasteEndMatch = 0
			if b == pasteEndBytes[0] {
				t.pasteEndMatch = 1
				return
			}
			t.notePasteByte(b)
			return
		}
		if t.inOSC {
			if t.oscEsc {
				t.oscEsc = false
				if b == '\\' {
					t.inOSC = false
					t.prevBackslash = false
					t.prevEsc = false
					return
				}
				t.inOSC = false
				feedByte(0x1b)
				feedByte(b)
				return
			}
			if b == 0x07 || b == 0x18 || b == 0x1a {
				t.inOSC = false
				t.prevBackslash = false
				t.prevEsc = false
				return
			}
			if b == 0x1b {
				t.oscEsc = true
				return
			}
			return
		}
		if t.escLen > 0 || b == 0x1b {
			if t.escLen < len(t.escBuf) {
				t.escBuf[t.escLen] = b
				t.escLen++
			} else {
				// Overlong escape sequence: discard safely without logging.
				t.escLen = 0
				t.prevBackslash = false
				t.prevEsc = false
				return
			}
			seq := t.escBuf[:t.escLen]
			if len(seq) == 1 {
				return
			}
			switch seq[1] {
			case '[':
				// CSI sequence ends at final byte 0x40..0x7e.
				if len(seq) == 2 {
					return
				}
				if b >= 0x40 && b <= 0x7e {
					t.escLen = 0
					t.handleCSISequence(seq, &submits, &afterSubmit, &cancelled)
					return
				}
				if b >= 0x20 && b < 0x40 {
					return
				}
				// Invalid CSI byte: abort sequence and reconsider b.
				t.escLen = 0
				t.prevBackslash = false
				t.prevEsc = false
				feedByte(b)
				return
			case ']':
				// OSC clipboard paste markers (\x1b]52; or \x1b]5522;).
				if bytes.Equal(seq, []byte("\x1b]52;")) || bytes.Equal(seq, []byte("\x1b]5522;")) {
					t.escLen = 0
					t.inOSC = true
					t.oscEsc = false
					t.hasContent = true
					t.prevBackslash = false
					t.prevEsc = false
					markAfter()
					return
				}
				if bytes.HasPrefix([]byte("\x1b]52;"), seq) || bytes.HasPrefix([]byte("\x1b]5522;"), seq) {
					return
				}
				// Other OSC: consume until BEL/ST without marking content.
				t.escLen = 0
				t.inOSC = true
				t.oscEsc = false
				t.prevBackslash = false
				t.prevEsc = false
				if b == 0x07 {
					t.inOSC = false
				}
				return
			case 'O':
				// SS3 sequence (3 bytes, e.g. F1-F4 / application arrows).
				if len(seq) < 3 {
					return
				}
				t.escLen = 0
				t.prevBackslash = false
				t.prevEsc = false
				return
			default:
				// ESC + single byte (e.g. Alt+Enter = \x1b\r or Alt+key).
				t.escLen = 0
				t.prevBackslash = false
				t.prevEsc = false
				return
			}
		}

		// Ground-state byte handling.
		switch b {
		case '\r':
			if t.prevBackslash || t.prevEsc {
				t.prevBackslash = false
				t.prevEsc = false
				return
			}
			submits++
			t.prevBackslash = false
			t.prevEsc = false
			return
		case 0x03, 0x04, 0x15:
			// Ctrl-C, Ctrl-D, Ctrl-U cancel or clear the active line.
			cancelled = true
			t.prevBackslash = false
			t.prevEsc = false
			return
		case '\n', '\t', '\b', 0x7f:
			markAfter()
			t.prevBackslash = false
			t.prevEsc = false
			return
		case '\\':
			markAfter()
			t.notePrintableByte(b)
			t.prevBackslash = true
			t.prevEsc = false
			return
		default:
			markAfter()
			if b >= 0x20 {
				t.notePrintableByte(b)
			}
			t.prevBackslash = false
			t.prevEsc = false
		}
	}

	for _, b := range data {
		feedByte(b)
	}
	if flushEsc && t.escLen == 1 && t.escBuf[0] == 0x1b {
		t.escLen = 0
		t.prevEsc = true
		t.prevBackslash = false
	}
	return submits, afterSubmit, cancelled
}

// Normalize modifyOtherKeys Enter so draft accounting and interactive
// attribution use the same Kitty press/repeat, modifier and release rules.
func parseSubmitKey(seq []byte) (kittyKey, bool) {
	if bytes.Equal(seq, []byte("\x1b[27;1;13~")) {
		return kittyKey{code: 13, mods: 1, event: 1}, true
	}
	return parseKittyCSIu(seq)
}

func (k kittyKey) isEnter() bool { return k.code == 13 || k.code == 57414 }

func (k kittyKey) submits() bool { return k.isEnter() && k.mods == 1 && k.event != 3 }

func (t *interactiveSubmitTracker) handleCSISequence(seq []byte, submits *int, afterSubmit, cancelled *bool) {
	if bytes.Equal(seq, pasteStartBytes) {
		if *submits > 0 {
			*afterSubmit = true
		}
		t.inPaste = true
		t.pasteEndMatch = 0
		return
	}
	if bytes.Equal(seq, pasteEndBytes) {
		t.inPaste = false
		t.pasteEndMatch = 0
		return
	}
	if k, ok := parseSubmitKey(seq); ok {
		if k.event == 3 || isKittyModifierCode(k.code) {
			return // passive key
		}
		if k.isEnter() {
			if k.submits() && !t.prevBackslash && !t.prevEsc {
				*submits++
			}
			t.prevBackslash = false
			t.prevEsc = false
			return
		}
		if k.mods == 5 && (k.code == 'c' || k.code == 'C' || k.code == 'd' || k.code == 'D' || k.code == 'u' || k.code == 'U') {
			*cancelled = true
			t.prevBackslash = false
			t.prevEsc = false
			return
		}
		if k.code == 27 && k.mods == 1 {
			t.prevEsc = true
			t.prevBackslash = false
			return
		}
		if k.code >= 32 && k.code != 127 && (k.mods == 1 || k.mods == 2) {
			if *submits > 0 {
				*afterSubmit = true
			}
			t.hasContent = true
			if !t.sawFirstNonSpace && k.code != ' ' {
				t.sawFirstNonSpace = true
				if k.code == '/' {
					t.startsWithSlash = true
				}
			}
			t.prevBackslash = k.code == '\\' && k.mods == 1
			t.prevEsc = false
			return
		}
	}
	// All other CSI sequences (arrows, Home/End, Delete, F-keys, etc.) do not
	// count as interactive text content and do not trigger submit.
	t.prevBackslash = false
	t.prevEsc = false
}

// isUnambiguousPhysicalViewer reports whether v is a verified physical TTY
// viewer and the sole active client attached to this supervised run.
// Called with s.control held.
func (s *supervisor) isUnambiguousPhysicalViewer(v *viewer) bool {
	if v == nil || v.pid <= 0 || !v.viewport || v.actor.Kind != "tty" || v.actor.ID == "" {
		return false
	}
	if s.display == nil {
		return false
	}
	s.display.Lock()
	defer s.display.Unlock()
	if len(s.display.viewers) != 1 || s.display.viewers[0] != v {
		return false
	}
	for _, nc := range s.nativeClients {
		if nc == nil {
			continue
		}
		if nc.pid != v.pid || (nc.actor.ID != "" && nc.actor.ID != v.actor.ID) {
			return false
		}
	}
	return true
}

// startOriginRecorder launches the off-hot-path background attribution writer.
func (s *supervisor) startOriginRecorder() {
	s.originCh = make(chan pendingOriginEvent, 16)
	s.originDone = make(chan struct{})
	go s.runOriginRecorder()
}

// closeOriginRecorderLocked seals the channel under s.control and returns the
// completion channel to await AFTER releasing s.control.
func (s *supervisor) closeOriginRecorderLocked() <-chan struct{} {
	if s.originCh == nil || s.originClosed {
		return nil
	}
	s.originClosed = true
	close(s.originCh)
	return s.originDone
}

// enqueueNativeSubmitLocked pushes a bounded native submit marker off the
// keystroke hot path without blocking or performing disk/store I/O.
// Called with s.control held.
func (s *supervisor) enqueueNativeSubmitLocked() {
	if s.originCh == nil || s.originClosed || s.claimed == "" {
		return
	}
	ev := pendingOriginEvent{
		kind:         originEventNativeSubmit,
		sessionID:    s.claimed,
		runID:        s.info.RunID,
		switched:     s.switched,
		needsObserve: s.spec.nativeIdentityFormat() != "" && (s.registry == nil || s.registry.path == ""),
		sentAt:       time.Now().UTC(),
	}
	select {
	case s.originCh <- ev:
	default:
		// Never block the interactive PTY hot path if saturated.
	}
}

// enqueueSendOriginLocked records a confirmed guarded send (Op:"send_ready")
// asynchronously using only its precomputed digest.
// Called with s.control held.
func (s *supervisor) enqueueSendOriginLocked(sessionID, origin, digest string, sentAt, deliveredAt time.Time) {
	if s.originCh == nil || s.originClosed || sessionID == "" || digest == "" {
		return
	}
	ev := pendingOriginEvent{
		kind:        originEventSend,
		sessionID:   sessionID,
		origin:      origin,
		digest:      digest,
		sentAt:      sentAt,
		deliveredAt: deliveredAt,
	}
	select {
	case s.originCh <- ev:
	default:
	}
}

func (s *supervisor) runOriginRecorder() {
	defer close(s.originDone)
	for ev := range s.originCh {
		switch ev.kind {
		case originEventNativeSubmit:
			id := ev.sessionID
			s.control.Lock()
			if s.switched != ev.switched {
				id = ""
			} else if ev.needsObserve {
				if info, err := s.observe(); err == nil && info.ID != "" && s.switched == ev.switched {
					id = info.ID
				} else if s.switched != ev.switched {
					id = ""
				}
			} else if s.claimed != ev.sessionID {
				id = ""
			}
			s.control.Unlock()
			if id != "" && axdir.ValidateSessionID(id) == nil {
				_ = messageorigin.RecordNativeSubmit(id, ev.runID, ev.sentAt)
			}
		case originEventSend:
			if ev.sessionID != "" && axdir.ValidateSessionID(ev.sessionID) == nil && ev.digest != "" {
				_ = messageorigin.RecordSend(messageorigin.SendEvent{
					SessionID:   ev.sessionID,
					Origin:      ev.origin,
					Digest:      ev.digest,
					SentAt:      ev.sentAt,
					DeliveredAt: ev.deliveredAt,
				})
			}
		}
	}
}
