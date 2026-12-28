//go:build darwin || linux

package broker

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

// Explicit nonblocking reads let us drain final output even on platforms
// where a PTY master cannot be interrupted by closing it from another thread.
func (s *supervisor) readOutput() {
	fd := int(s.master.Fd())
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	var buf [16384]byte
	// A disowned descendant can keep writing after the harness exits.
	// Bound the final drain even when the master never becomes idle.
	remaining := 64
	for {
		select {
		case <-s.exited:
			remaining--
			if remaining == 0 {
				return
			}
		default:
		}
		off := 0
		var err error
		for off < len(buf) {
			var n int
			n, err = unix.Read(fd, buf[off:])
			if n > 0 {
				off += n
				continue
			}
			if err == unix.EINTR {
				continue
			}
			break
		}
		if off > 0 {
			s.display.output(buf[:off])
			if off == len(buf) || err == unix.EAGAIN {
				continue
			}
			return
		}
		if err != unix.EAGAIN {
			return
		}
		select {
		case <-s.exited:
			return
		default:
		}
		if _, err := unix.Poll(poll, 100); err != nil && err != unix.EINTR {
			return
		}
	}
}

func (s *supervisor) writePTY(data []byte) error {
	fd := int(s.master.Fd())
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
	deadline := time.Now().Add(2 * time.Second)
	for len(data) > 0 {
		select {
		case <-s.exited:
			return io.ErrClosedPipe
		default:
		}
		n, err := unix.Write(fd, data)
		if n > 0 {
			data = data[n:]
		}
		if err == nil || err == unix.EINTR {
			continue
		}
		if err != unix.EAGAIN {
			return err
		}
		if time.Now().After(deadline) {
			return errors.New("Session PTY input stalled")
		}
		if _, err := unix.Poll(poll, 50); err != nil && err != unix.EINTR {
			return err
		}
	}
	return nil
}

func (s *supervisor) send(req request) error {
	var bracket bool
	if len(req.Data) > 0 {
		if s.display != nil {
			s.display.Lock()
			bracket = s.display.modes[ansi.ModeBracketedPaste]
			s.display.Unlock()
		}
		if bracket && bytes.Contains(req.Data, pasteEndBytes) {
			return fmt.Errorf("%w: staged input cannot contain bracketed paste end sequence", ErrInvalidInput)
		}
	}
	if req.Interrupt || len(req.Data) > 0 || req.Enter {
		if s.display != nil {
			s.display.discardStartupQueries()
		}
		s.inputSeq++
		s.lastInputAt = time.Now()
	}
	if req.Interrupt {
		if err := s.writePTY([]byte{3}); err != nil {
			return err
		}
		if len(req.Data) == 0 {
			s.submitOrigin.onMachineInput(true)
		}
	}
	if len(req.Data) > 0 {
		s.submitOrigin.onMachineInput(false)
		s.viewer.unsubmittedDraft = true
		if !s.viewer.pendingSequence() {
			s.viewer.lastUserByte = req.Data[len(req.Data)-1]
		}
		if bracket {
			if err := s.writePTY([]byte(ansi.BracketedPasteStart)); err != nil {
				return err
			}
		}
		if err := s.writePTY(req.Data); err != nil {
			return fmt.Errorf("%w: %v", ErrStaged, err)
		}
		if bracket {
			if err := s.writePTY([]byte(ansi.BracketedPasteEnd)); err != nil {
				return fmt.Errorf("%w: %v", ErrStaged, err)
			}
		}
	}
	if req.Enter {
		if len(req.Data) > 0 {
			// Recheck after staging. Never submit to a switched conversation.
			info, err := s.observe()
			if err != nil || info.ID != req.ID {
				return ErrStaged
			}
		}
		if err := s.writePTY([]byte{'\r'}); err != nil {
			if len(req.Data) > 0 {
				return fmt.Errorf("%w: %v", ErrStaged, err)
			}
			return err
		}
		s.submitOrigin.onMachineInput(true)
		if !s.viewer.pendingSequence() {
			if len(req.Data) == 0 {
				if s.viewer.lastUserByte != '\\' && s.viewer.lastUserByte != 0x1b {
					s.viewer.unsubmittedDraft = false
				}
			} else if req.Data[len(req.Data)-1] != '\\' && req.Data[len(req.Data)-1] != 0x1b {
				s.viewer.unsubmittedDraft = false
			}
			s.viewer.lastUserByte = '\r'
		}
	}
	return nil
}

func (s *supervisor) view(v *viewer) {
	s.display.Lock()
	v.writing = true
	s.display.Unlock()
	go v.writeOutput()
	for {
		var req request
		if readMessage(v.conn, &req) != nil {
			return
		}
		s.control.Lock()
		// Physical terminals follow the original process through /new.
		// Never put a native store scan or RPC in their keystroke path.
		var err error
		select {
		case <-s.exited:
			err = io.ErrClosedPipe
		default:
			if v.pid == 0 {
				info, e := s.observe()
				s.display.Lock()
				if e != nil || info.ID != v.id {
					err = errStale
				}
				s.display.Unlock()
			}
		}
		if err == nil {
			switch req.Op {
			case "scroll", "live", "redraw", "wheel":
				if !v.viewport {
					err = errors.New("not an interactive AgentSwitch viewer")
				} else if req.Op == "redraw" {
					s.display.Lock()
					v.alt = false // the picker or catch-up returned to the main screen
					v.focusMode = false
					v.wheelActive = false
					v.dropRelease = false
					v.syncModes = true
					v.history = nil
					v.caps.resetTerminalState()
					s.display.refresh(v)
					s.display.markGraphicsRedrawLocked(v)
					s.display.Unlock()
					if s.display.takeGraphicsRedraw(v) {
						s.requestNativeRedraw()
					}
				} else if req.Op == "wheel" {
					s.display.toggleWheelCapture(v)
				} else {
					s.display.Lock()
					wasHistory := v.history != nil
					s.display.Unlock()
					s.display.scroll(v, req.Lines)
					if wasHistory {
						s.display.Lock()
						if v.history == nil {
							s.display.markGraphicsRedrawLocked(v)
						}
						s.display.Unlock()
						if s.display.takeGraphicsRedraw(v) {
							s.requestNativeRedraw()
						}
					}
				}
			case "write", "mouse":
				if v.viewport {
					var parts []inputPart
					parts, err = s.display.inputParts(v, s.master, req, v.intent.feedComplete)
					if err == nil {
						err = s.writeViewerParts(v, parts)
					}
					if err == nil && s.display.takeGraphicsRedraw(v) {
						s.requestNativeRedraw()
					}
				} else if req.Op != "write" {
					err = errors.New("not an interactive AgentSwitch viewer")
				} else {
					data := s.display.filterNonViewportWrite(v, req.Data)
					meaningful := v.intent.feed(data)
					if len(data) > 0 {
						s.display.Lock()
						var track, encoding ansi.DECMode
						if len(s.display.viewers) > 0 && s.display.viewers[0] == v {
							track, encoding = s.display.mouseTrack, s.display.mouseEncoding
						}
						s.display.Unlock()
						s.noteViewerWriteMouse(data, track, encoding)
						err = s.writePTY(data)
						if err == nil && meaningful {
							s.submitOrigin.onAmbiguousWrite(data)
							s.note(v.actor, "input", v.pid != 0)
						}
					}
				}
			case "resize":
				err = s.display.resize(v, s.master, req.Cols, req.Rows)
				if err == nil && s.display.takeGraphicsRedraw(v) {
					s.requestNativeRedraw()
				}
			default:
				err = errors.New("unknown AgentSwitch viewer request")
			}
		}
		if err == nil {
			v.enqueue(nil) // empty output frame acknowledges one mutation
		}
		s.control.Unlock()
		if err != nil {
			return
		}
	}
}

func (s *supervisor) writeViewerParts(v *viewer, parts []inputPart) error {
	for _, part := range parts {
		if len(part.data) == 0 {
			continue
		}
		if part.mouse || part.protocol {
			if s.viewer.pendingSequence() {
				if part.focus && s.display != nil {
					s.display.Lock()
					s.display.appFocus = 0
					s.display.Unlock()
				}
				continue
			}
			if err := s.writePTY(part.data); err != nil {
				return err
			}
			continue
		}
		if part.flushEsc {
			s.noteViewerWriteComplete(part.data)
		} else {
			s.noteViewerWrite(part.data)
		}
		if err := s.writePTY(part.data); err != nil {
			return err
		}
		if part.user {
			if s.isUnambiguousPhysicalViewer(v) {
				if s.submitOrigin.feedPhysicalUser(v.actor.ID, part.data, part.flushEsc) {
					s.enqueueNativeSubmitLocked()
				}
			} else {
				s.submitOrigin.onAmbiguousWrite(part.data)
			}
			s.note(v.actor, "input", v.pid != 0)
		}
	}
	return nil
}

// closeViewerPendingSequences terminates any open bracketed paste and drops
// locally buffered clipboard replies on disconnect so the harness PTY
// and surviving viewers' mouse/readiness state are never wedged. Called with
// s.control held before leaveSync writes any promotion focus transition.
func (s *supervisor) closeViewerPendingSequences(v *viewer) {
	if v == nil {
		return
	}
	s.display.Lock()
	inPaste := v.inPaste
	v.inPaste, v.pasteEnd = false, 0
	v.caps.paste5522 = osc5522Packet{}
	v.caps.inOSC52, v.caps.osc52Body, v.caps.osc52Discard = false, false, false
	v.caps.osc52Esc, v.caps.osc52Len, v.caps.osc52Buf = false, 0, nil
	s.display.Unlock()
	if inPaste && s.viewer.inPaste {
		s.submitOrigin.onPasteAbort()
		s.noteViewerWrite(pasteEndBytes)
		_ = s.writePTY(pasteEndBytes)
	}
}
