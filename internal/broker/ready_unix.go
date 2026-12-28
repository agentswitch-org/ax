//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

const maxEscBuf = 256

var (
	pasteStartBytes = []byte(ansi.BracketedPasteStart)
	pasteEndBytes   = []byte(ansi.BracketedPasteEnd)
	oscReplyHeaders = [][]byte{[]byte("4;"), []byte("10;"), []byte("11;"), []byte("12;")}
	dcsReplyHeaders = [][]byte{[]byte(">|"), []byte("!|"), []byte("1$r"), []byte("0$r"), []byte("1+r"), []byte("0+r")}
)

// viewerInputState incrementally frames the viewer byte stream delivered to the
// PTY master across arbitrary Write chunk boundaries. Pure terminal protocol
// replies do not dirty drafts or advance inputSeq; incomplete escape sequences
// and active bracketed pastes stay fail-closed until cleanly completed.
type viewerInputState struct {
	unsubmittedDraft bool
	inPaste          bool
	pasteEndMatch    int
	lastUserByte     byte
	escBuf           []byte
	inOSC5522        bool
	osc5522Esc       bool
	osc5522Len       int
	inOSC52          bool
	osc52Body        bool
	osc52Discard     bool
	osc52Esc         bool
	osc52Len         int
	osc52SelLen      int
	filterScroll     bool // client attribution only; never alter PTY readiness
}

func (v *viewerInputState) hasDraft() bool {
	return v.unsubmittedDraft || v.inPaste || v.inOSC5522 || v.inOSC52 || len(v.escBuf) > 0
}

func (v *viewerInputState) pendingSequence() bool {
	return v.inPaste || v.inOSC5522 || v.inOSC52 || len(v.escBuf) > 0
}

func (v *viewerInputState) feed(data []byte) bool {
	return v.feedWithMouse(data, 0, 0)
}

// flushPendingEsc commits any incomplete escape prefix still buffered in
// escBuf as literal user bytes (for example a standalone Escape key already
// disambiguated by a physical viewport viewer). Active bracketed pastes span
// multiple writes and remain open.
func (v *viewerInputState) flushPendingEsc() bool {
	if v.inPaste || len(v.escBuf) == 0 {
		return false
	}
	pending := append([]byte(nil), v.escBuf...)
	v.escBuf = v.escBuf[:0]
	for _, b := range pending {
		v.commitUserByte(b)
	}
	return true
}

func (v *viewerInputState) feedComplete(data []byte) bool {
	sawUser := v.feed(data)
	if v.flushPendingEsc() {
		sawUser = true
	}
	return sawUser
}

func (v *viewerInputState) feedWithMouse(data []byte, track, encoding ansi.DECMode) bool {
	sawUser := false
	for _, b := range data {
		if v.feedByteWithMouse(b, track, encoding) {
			sawUser = true
		}
	}
	return sawUser
}

func (v *viewerInputState) feedByte(b byte) bool {
	return v.feedByteWithMouse(b, 0, 0)
}

func (v *viewerInputState) feedByteWithMouse(b byte, track, encoding ansi.DECMode) bool {
	if v.inPaste {
		v.unsubmittedDraft = true
		if b == pasteEndBytes[v.pasteEndMatch] {
			v.pasteEndMatch++
			if v.pasteEndMatch == len(pasteEndBytes) {
				v.inPaste = false
				v.pasteEndMatch = 0
			}
		} else {
			// Only literal paste bytes replace a preceding escape. A failed
			// end-marker prefix was content, but an empty paste adds none.
			if v.pasteEndMatch > 0 {
				v.lastUserByte = pasteEndBytes[v.pasteEndMatch-1]
			}
			if b == pasteEndBytes[0] {
				v.pasteEndMatch = 1
			} else {
				v.pasteEndMatch = 0
				v.lastUserByte = b
			}
		}
		return true
	}
	if v.inOSC5522 {
		v.unsubmittedDraft = true
		v.osc5522Len++
		if v.osc5522Esc {
			v.osc5522Esc = false
			if b == '\\' {
				v.inOSC5522, v.osc5522Len = false, 0
				v.lastUserByte = '~'
				return true
			}
			v.inOSC5522, v.osc5522Len = false, 0
			v.commitUserByte(0x1b)
			return v.feedByteWithMouse(b, track, encoding)
		}
		if b == 0x07 {
			v.inOSC5522, v.osc5522Len = false, 0
			v.lastUserByte = '~'
			return true
		}
		if b == 0x1b {
			v.osc5522Esc = true
			return true
		}
		if b < 0x20 || b > 0x7e || v.osc5522Len > maxOSC5522DataBytes {
			v.inOSC5522, v.osc5522Len = false, 0
			v.commitUserByte(b)
			return true
		}
		v.lastUserByte = b
		return true
	}
	if v.inOSC52 {
		v.unsubmittedDraft = true
		if v.osc52Esc {
			v.osc52Esc = false
			if b == '\\' {
				v.inOSC52, v.osc52Body, v.osc52Discard, v.osc52Len, v.osc52SelLen = false, false, false, 0, 0
				v.lastUserByte = '~'
				return true
			}
			v.inOSC52, v.osc52Body, v.osc52Discard, v.osc52Len, v.osc52SelLen = false, false, false, 0, 0
			v.commitUserByte(0x1b)
			return v.feedByteWithMouse(b, track, encoding)
		}
		if b == 0x07 || b == 0x18 || b == 0x1a {
			v.inOSC52, v.osc52Body, v.osc52Discard, v.osc52Len, v.osc52SelLen = false, false, false, 0, 0
			v.lastUserByte = '~'
			return true
		}
		if b == 0x1b {
			v.osc52Esc = true
			return true
		}
		if v.osc52Discard {
			v.lastUserByte = '~'
			return true
		}
		if !v.osc52Body {
			if b == ';' {
				v.osc52Body = true
				return true
			}
			v.osc52SelLen++
			if v.osc52SelLen > 16 || !isOSC52SelectionByte(b) {
				v.osc52Discard = true
			}
			return true
		}
		v.osc52Len++
		if !isBase64Byte(b) || v.osc52Len > maxOSC5522DataBytes {
			v.osc52Discard = true
			v.lastUserByte = '~'
			return true
		}
		v.lastUserByte = b
		return true
	}
	if len(v.escBuf) == 0 {
		if b == 0x1b {
			v.escBuf = append(v.escBuf, b)
			return false
		}
		v.commitUserByte(b)
		return true
	}
	v.escBuf = append(v.escBuf, b)
	if v.filterScroll && len(v.escBuf) >= 3 && v.escBuf[1] == '[' {
		switch v.escBuf[2] {
		case '<', 'M':
			// SGR or legacy X10 wheel reports may span several writes.
			if v.escBuf[2] == 'M' {
				if len(v.escBuf) > 3 && b < 0x20 {
					break
				}
				if len(v.escBuf) < 6 {
					return false
				}
				if ev, ok := parseX10Mouse(v.escBuf); ok && (ev.wheelUp || ev.wheelDown) {
					v.escBuf = v.escBuf[:0]
					return false
				}
			} else if len(v.escBuf) < maxEscBuf && b >= 0x20 && b < 0x40 {
				return false
			} else if ev, ok := parseSGRMouse(v.escBuf); ok && (ev.wheelUp || ev.wheelDown) {
				v.escBuf = v.escBuf[:0]
				return false
			}
		case '5', '6':
			if b == '~' {
				v.escBuf = v.escBuf[:0]
				return false
			}
		}
	}
	cls := classifyEsc(v.escBuf)
	switch cls {
	case escProtocolReply, escInBandResize:
		v.escBuf = v.escBuf[:0]
		return false
	case escPasteStart, escPasteEnd:
		v.escBuf = v.escBuf[:0]
		v.inPaste = cls == escPasteStart
		v.pasteEndMatch = 0
		v.unsubmittedDraft = true
		return true
	case escOSC5522DataStart:
		v.escBuf = v.escBuf[:0]
		v.inOSC5522, v.osc5522Esc, v.osc5522Len = true, false, 0
		v.unsubmittedDraft, v.lastUserByte = true, '~'
		return true
	case escOSC5522DataComplete:
		v.escBuf = v.escBuf[:0]
		v.unsubmittedDraft, v.lastUserByte = true, '~'
		return true
	case escOSC52DataStart:
		v.escBuf = v.escBuf[:0]
		v.inOSC52, v.osc52Body, v.osc52Discard, v.osc52Esc, v.osc52Len, v.osc52SelLen = true, false, false, false, 0, 0
		v.unsubmittedDraft, v.lastUserByte = true, '~'
		return true
	case escOSC52DataComplete:
		v.escBuf = v.escBuf[:0]
		v.unsubmittedDraft, v.lastUserByte = true, '~'
		return true
	}
	mcls := classifyMouse(v.escBuf, track, encoding, false)
	if mcls == escMouse {
		v.escBuf = v.escBuf[:0]
		return false
	}
	if (cls == escPrefix || mcls == escPrefix) && len(v.escBuf) < maxEscBuf {
		return false
	}
	if k, ok := parseSubmitKey(v.escBuf); ok {
		v.escBuf = v.escBuf[:0]
		switch {
		case k.event == 3 || isKittyModifierCode(k.code):
			// Passive keys are not protocol replies, but add no text.
			// Preserve any preceding escape just as viewport filtering does.
			return true
		case k.submits():
			v.commitUserByte('\r')
		case k.mods == 1 && (k.code == '\\' || k.code == 0x1b):
			v.commitUserByte(byte(k.code))
		default:
			v.commitUserByte(b)
		}
		return true
	}
	// Kitty alternate codes and event types contain colons that are not
	// valid terminal-reply prefixes. Keep them pending until the final byte.
	if classifyKittyPassiveKey(v.escBuf) == escPrefix {
		return false
	}
	first := v.escBuf[0]
	tail := append([]byte(nil), v.escBuf[1:]...)
	v.escBuf = v.escBuf[:0]
	v.commitUserByte(first)
	for _, tb := range tail {
		v.feedByteWithMouse(tb, track, encoding)
	}
	return true
}

func (v *viewerInputState) commitUserByte(b byte) {
	if b == '\r' && v.lastUserByte != '\\' && v.lastUserByte != 0x1b {
		v.unsubmittedDraft = false
	} else {
		v.unsubmittedDraft = true
	}
	v.lastUserByte = b
}

// Readiness queries live PTY readiness and input accounting for one pinned run.
func Readiness(ctx context.Context, id, runID string) (ReadyStatus, error) {
	r, err := callSupervisor(ctx, request{Op: "ready", ID: id, RunID: runID})
	if err != nil {
		return ReadyStatus{}, err
	}
	if r.Ready == nil || r.Ready.Info.ID != id || r.Ready.Info.RunID != runID {
		return ReadyStatus{}, errStale
	}
	return *r.Ready, nil
}

// SendReady atomically verifies PTY readiness, no unsubmitted draft, idle live
// feed and exact input sequence under the supervisor lock before writing text
// and Enter. A pre-write refusal returns ErrNotReady without touching the PTY.
func SendReady(ctx context.Context, id, runID, text string, expectInputSeq uint64) (uint64, error) {
	if text == "" {
		return 0, errors.New("empty guarded send")
	}
	r, err := callSupervisor(ctx, request{
		Op: "send_ready", ID: id, RunID: runID, Data: []byte(text), Enter: true, ExpectInputSeq: expectInputSeq,
	})
	return r.InputSeq, err
}

// InterruptReady atomically verifies the pinned run, PTY ownership and exact
// input sequence under the supervisor lock before writing Ctrl-C.
func InterruptReady(ctx context.Context, id, runID string, expectInputSeq uint64) (uint64, error) {
	r, err := callSupervisor(ctx, request{
		Op: "interrupt_ready", ID: id, RunID: runID, Interrupt: true, ExpectInputSeq: expectInputSeq,
	})
	return r.InputSeq, err
}

// An unfinished rich paste has not reached the shared PTY yet. It still
// blocks guarded actions, but must not suppress another terminal's focus.
func (d *display) pendingClipboardLocked() bool {
	if len(d.viewers) == 0 {
		return false
	}
	v := d.viewers[0]
	p := &v.caps.paste5522
	prefix := v.replyBuf
	if !v.viewport {
		prefix = v.caps.nonVPBuf
	}
	return !p.discard && (p.active || len(prefix) >= 2 && bytes.HasPrefix([]byte(osc5522Start), prefix))
}

// readyStatus runs under s.control.
func (s *supervisor) readyStatus(info Info) ReadyStatus {
	st := ReadyStatus{
		Info:             info,
		UnsubmittedDraft: s.viewer.hasDraft(),
		LastInputAt:      s.lastInputAt,
		InputSeq:         s.inputSeq,
	}
	select {
	case <-s.exited:
		return st
	default:
	}
	fd := int(s.master.Fd())
	if t, err := ptyTermios(fd); err == nil {
		st.RawMode = t.Lflag&(unix.ICANON|unix.ECHO) == 0
	}
	if pgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP); err == nil {
		st.ForegroundOK = pgrp > 0 && pgrp == s.info.PID
	}
	s.display.Lock()
	st.BracketedPaste = s.display.modes[ansi.ModeBracketedPaste]
	st.HasOutput = s.display.hasOutput
	st.UnsubmittedDraft = st.UnsubmittedDraft || s.display.pendingClipboardLocked()
	s.display.Unlock()
	if s.feed.source != "" {
		s.feed.mu.Lock()
		e, fid := s.feed.last, s.feed.id
		s.feed.mu.Unlock()
		// Native feed events are lifecycle transitions, not heartbeats: keep
		// the latest authenticated phase for this live Session even across
		// turns or tool runs lasting longer than 30s until replaced by a newer
		// lifecycle event (such as "idle").
		if fid == info.ID && e.Seq > 0 && e.Source == s.feed.source && e.valid() {
			st.FeedPhase = e.Phase
		}
	}
	return st
}

// sendGuarded runs under s.control. Refuses with ErrNotReady before writing
// any byte if the PTY is not ready, has an existing draft, is busy in live
// feed, or saw concurrent input since expectInputSeq.
func (s *supervisor) sendGuarded(info Info, req request) (uint64, error) {
	if len(req.Data) == 0 || !req.Enter || req.Interrupt {
		return 0, fmt.Errorf("%w: guarded send requires text and enter without interrupt", ErrNotReady)
	}
	st := s.readyStatus(info)
	if st.InputSeq != req.ExpectInputSeq {
		return 0, fmt.Errorf("%w: concurrent input detected", ErrNotReady)
	}
	if !st.PTYReady() {
		return 0, fmt.Errorf("%w: interactive harness PTY not initialized", ErrNotReady)
	}
	if st.UnsubmittedDraft {
		return 0, fmt.Errorf("%w: existing draft in PTY", ErrNotReady)
	}
	if st.FeedPhase != "" && st.FeedPhase != "idle" && !(req.AllowErrorRecovery && st.FeedPhase == "error") {
		return 0, fmt.Errorf("%w: harness reported %s", ErrNotReady, st.FeedPhase)
	}
	if err := s.send(req); err != nil {
		return 0, err
	}
	return s.inputSeq, nil
}

// interruptGuarded runs under s.control. Refuses with ErrNotReady before
// writing Ctrl-C if concurrent input arrived, a viewer sequence is pending,
// or the PTY is no longer ready.
func (s *supervisor) interruptGuarded(info Info, req request) (uint64, error) {
	if len(req.Data) != 0 || req.Enter || !req.Interrupt {
		return 0, fmt.Errorf("%w: guarded interrupt requires interrupt alone", ErrNotReady)
	}
	st := s.readyStatus(info)
	s.display.Lock()
	pasting := s.display.pendingClipboardLocked()
	s.display.Unlock()
	if st.InputSeq != req.ExpectInputSeq || s.viewer.pendingSequence() || pasting {
		return 0, fmt.Errorf("%w: concurrent input detected", ErrNotReady)
	}
	if !st.PTYReady() {
		return 0, fmt.Errorf("%w: interactive harness PTY not ready", ErrNotReady)
	}
	if err := s.send(req); err != nil {
		return 0, err
	}
	return s.inputSeq, nil
}

// noteViewerWrite runs under s.control on viewer PTY writes. Pure terminal
// protocol query replies and focus notifications do not count as user input.
func (s *supervisor) noteViewerWrite(data []byte) {
	s.noteViewerWriteMouse(data, 0, 0)
}

// noteViewerWriteComplete runs under s.control on viewport-parsed user chunks
// whose trailing standalone Escape (or rejected escape prefix) has already
// been disambiguated from CSI/OSC/DCS/mouse replies.
func (s *supervisor) noteViewerWriteComplete(data []byte) {
	if len(data) == 0 {
		return
	}
	if s.viewer.feedComplete(data) {
		s.inputSeq++
		s.lastInputAt = time.Now()
	}
}

func (s *supervisor) noteViewerWriteMouse(data []byte, track, encoding ansi.DECMode) {
	if len(data) == 0 {
		return
	}
	if s.viewer.feedWithMouse(data, track, encoding) {
		s.inputSeq++
		s.lastInputAt = time.Now()
	}
}

// isTerminalProtocolReply reports whether data consists solely of complete
// automatic terminal query responses or focus events, with no keystrokes,
// paste markers, or incomplete trailing escape sequences.
func isTerminalProtocolReply(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	var st viewerInputState
	return !st.feed(data) && !st.hasDraft()
}

type escClass uint8

const (
	escReject escClass = iota
	escPrefix
	escProtocolReply
	escPasteStart
	escPasteEnd
	escMouse
	escInBandResize
	escOSC5522DataStart
	escOSC5522DataComplete
	escOSC52DataStart
	escOSC52DataComplete
	escPassiveKey
)

func classifyEsc(b []byte) escClass {
	if len(b) == 0 || b[0] != 0x1b {
		return escReject
	}
	if len(b) == 1 {
		return escPrefix
	}
	switch b[1] {
	case '[':
		return classifyCSIEsc(b)
	case ']':
		if cls := classifyTerminatedEsc(b, oscReplyHeaders, true); cls != escReject {
			return cls
		}
		if cls := classifyOSC5522(b); cls != escReject {
			return cls
		}
		return classifyOSC52(b)
	case 'P':
		return classifyTerminatedEsc(b, dcsReplyHeaders, false)
	case '_':
		return classifyKittyGraphicsReply(b)
	default:
		return escReject
	}
}

func classifyCSIEsc(b []byte) escClass {
	if bytes.Equal(b, pasteStartBytes) {
		return escPasteStart
	}
	if bytes.Equal(b, pasteEndBytes) {
		return escPasteEnd
	}
	pastePrefix := bytes.HasPrefix(pasteStartBytes, b) || bytes.HasPrefix(pasteEndBytes, b)
	if len(b) == 2 {
		return escPrefix
	}
	if len(b) == 3 && (b[2] == 'I' || b[2] == 'O') {
		return escProtocolReply
	}
	i := 2
	var prefix byte
	if b[i] == '?' || b[i] == '>' {
		prefix = b[i]
		i++
		if i == len(b) {
			return escPrefix
		}
	}
	paramStart := i
	for i < len(b) && ((b[i] >= '0' && b[i] <= '9') || b[i] == ';') {
		i++
	}
	params := b[paramStart:i]
	if len(params) == 0 {
		if pastePrefix {
			return escPrefix
		}
		return escReject
	}
	if i == len(b) {
		if validCSIParamPrefix(prefix, params) || pastePrefix {
			return escPrefix
		}
		return escReject
	}
	if b[i] == '$' {
		if (prefix == 0 || prefix == '?') && validTwoNumParams(params) {
			if i == len(b)-1 {
				return escPrefix
			}
			if i == len(b)-2 && b[i+1] == 'y' {
				return escProtocolReply
			}
		}
		return escReject
	}
	if i != len(b)-1 {
		return escReject
	}
	switch b[i] {
	case 'c':
		if (prefix == '?' || prefix == '>') && validNumListParams(params) {
			return escProtocolReply
		}
	case 'R':
		if (prefix == 0 || prefix == '?') && validTwoNumParams(params) {
			return escProtocolReply
		}
	case 'm':
		if prefix == '>' && validTwoNumParams(params) {
			return escProtocolReply
		}
	case 'n':
		if prefix == '?' && validNumListParams(params) {
			return escProtocolReply
		}
		if prefix == 0 && (string(params) == "0" || string(params) == "3") {
			return escProtocolReply
		}
	case 'u':
		if prefix == '?' && !bytes.ContainsRune(params, ';') {
			return escProtocolReply
		}
	case 't':
		if prefix == 0 {
			if validThreeNumXTWinOps(params) {
				return escProtocolReply
			}
			if _, ok := parseInBandResizeParams(params); ok {
				return escInBandResize
			}
		}
	}
	return escReject
}

func validCSIParamPrefix(prefix byte, params []byte) bool {
	if len(params) == 0 || params[0] == ';' || bytes.Contains(params, []byte(";;")) {
		return false
	}
	if prefix == 0 {
		if bytes.HasPrefix(params, []byte("48;")) {
			if len(params) > 35 || bytes.Count(params, []byte{';'}) > 4 {
				return false
			}
			return true
		}
		if bytes.Count(params, []byte{';'}) > 2 {
			return false
		}
	}
	return true
}

func validNumListParams(params []byte) bool {
	return len(params) > 0 && params[0] != ';' && params[len(params)-1] != ';' && !bytes.Contains(params, []byte(";;"))
}

func validTwoNumParams(params []byte) bool {
	return bytes.Count(params, []byte{';'}) == 1 && params[0] != ';' && params[len(params)-1] != ';'
}

func validThreeNumXTWinOps(params []byte) bool {
	return bytes.Count(params, []byte{';'}) == 2 &&
		(bytes.HasPrefix(params, []byte("4;")) || bytes.HasPrefix(params, []byte("6;")) || bytes.HasPrefix(params, []byte("8;"))) &&
		params[len(params)-1] != ';' && !bytes.Contains(params, []byte(";;"))
}

func matchHeaderPrefix(rest []byte, headers [][]byte) (headerLen int, isPrefix bool) {
	for _, h := range headers {
		if bytes.HasPrefix(rest, h) {
			return len(h), false
		}
		if bytes.HasPrefix(h, rest) {
			isPrefix = true
		}
	}
	return 0, isPrefix
}

func classifyTerminatedEsc(b []byte, headers [][]byte, allowBEL bool) escClass {
	hLen, isPrefix := matchHeaderPrefix(b[2:], headers)
	if hLen == 0 {
		if isPrefix {
			return escPrefix
		}
		return escReject
	}
	for i := 2 + hLen; i < len(b); i++ {
		if allowBEL && b[i] == 0x07 {
			if i == len(b)-1 {
				return escProtocolReply
			}
			return escReject
		}
		if b[i] == 0x1b {
			if i == len(b)-1 {
				return escPrefix
			}
			if i == len(b)-2 && b[i+1] == '\\' {
				return escProtocolReply
			}
			return escReject
		}
		if b[i] < 0x20 || b[i] > 0x7e {
			return escReject
		}
	}
	return escPrefix
}
