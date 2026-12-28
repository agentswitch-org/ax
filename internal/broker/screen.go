//go:build darwin || linux

package broker

import (
	"bytes"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
	"github.com/creack/pty"
)

func dimensions(cols, rows uint16) (uint16, uint16) {
	if cols == 0 || rows == 0 {
		return 100, 30
	}
	return min(cols, 512), min(rows, 256)
}

// A viewer receives an atomic snapshot followed by live chunks. A lagging
// peer is disconnected instead of blocking the PTY or losing stream bytes.
type viewer struct {
	conn         net.Conn
	display      *display
	id           string
	popup        string
	pid          int          // kernel peer PID for native tty viewers only
	actor        ClientRecord // supervisor.control; never used for ownership
	probe        sync.Mutex   // one outstanding identity probe per physical viewer
	cols, rows   uint16
	out          *viewerQueue
	done         chan struct{}
	writing      bool     // writeOutput goroutine is active and can flush deferred paints
	syncModes    bool     // full screen/mode resync required on next paint
	resync       bool     // projected deltas were deferred or resized; diff all visible rows without ED2
	pending      bool     // awaiting a safe snapshot after a join or role change
	lines        [][]byte // last projected row bodies, including style and positioning
	wrapped      []bool   // last projected soft-wrap continuation state per visible row
	streamActive bool     // viewer is currently projecting normal streamed text with reflow
	streamEpoch  uint64
	streamIDs    []streamRowID
	streamCursor uv.Position
	streamRing   streamRing   // bounded reusable wrapped-row scratch for stream projection
	streamBuf    bytes.Buffer // reusable fingerprint scratch avoiding per-row clones
	linkOpen     bool         // raw stream may have left an OSC 8 span active on this viewer
	origin       uv.Position
	cursor       uv.Position
	lastRow      int
	hidden       bool
	alt          bool
	seedMain     bool
	seedHistory  bool   // first physical main-screen snapshot only
	nativePushed uint64 // main ring boundary at the previous paint
	nativeEnd    uint64 // first unsaved row in main history + live grid
	cursorKeys   bool
	paste        bool
	viewport     bool   // physical client negotiated per-viewer history
	focusMode    bool   // physical viewport has DEC ?1004 focus reporting enabled
	focused      bool   // last genuine DEC focus state reported by this viewer
	focusSeq     uint64 // monotonic focus-in order for disconnect/resize tie-breaks
	wheelCapture bool   // per-terminal opt-in AX wheel capture for this viewer only
	wheelActive  bool   // wheelMode currently emitted on this viewer
	dropRelease  bool   // suppress trailing drag/release from a promoting or dropped press
	inPaste      bool   // bracketed paste framing for viewport focus/reply filter
	pasteEnd     int
	replyBuf     []byte // >=2-byte escape prefix across writes for focus/reply filter
	history      *scrollView
	intent       viewerInputState // frame replies per terminal, not across viewers
	caps         viewerCaps
	graphics     *viewerGraphics
}

func (v *viewer) enqueue(data []byte) {
	if !v.out.push(data) {
		v.conn.Close()
	}
}

func (v *viewer) canDeferProjected() bool {
	return v.pid != 0 && v.viewport && v.writing
}

func (v *viewer) writeOutput() {
	defer close(v.done)
	defer v.conn.Close()
	for {
		data, dirty, ok := v.out.next()
		if !ok {
			return
		}
		if dirty {
			if v.display != nil {
				v.display.flushProjected(v)
			}
			continue
		}
		_ = v.conn.SetWriteDeadline(time.Now().Add(viewerTimeout))
		if writeFrame(v.conn, data) != nil {
			return
		}
	}
}

func (d *display) flushProjected(v *viewer) {
	d.Lock()
	defer d.Unlock()
	if len(d.viewers) < 2 || d.viewers[0] == v || !slices.Contains(d.viewers[1:], v) ||
		!v.canDeferProjected() || v.history != nil || (!v.syncModes && !v.resync && !v.pending) {
		return
	}
	if d.syncing || !d.holdExpired && d.boundary.State() != parser.GroundState {
		if v.syncModes || v.pending {
			v.pending = true
		} else {
			v.resync = true
		}
		return
	}
	if v.out.busy() {
		if !v.syncModes && !v.pending {
			v.resync = true
		} else {
			v.syncModes = true
		}
		v.out.markDirty()
		return
	}
	full := v.syncModes || v.pending
	v.pending = false
	d.paint(v, full)
}

type display struct {
	sync.Mutex
	vt            *cvt.Emulator
	boundary      *ansi.Parser
	gridPrefix    []byte
	syncing       bool
	syncTimer     *time.Timer
	syncSeq       uint64
	syncDeadline  time.Time
	reset         bool
	hasOutput     bool
	outputID      func() string // called under the display lock only for ID-bound viewers
	modes         map[ansi.Mode]bool
	viewers       []*viewer // only the size owner at index zero receives raw PTY bytes
	physical      []*viewer // attachment order, unaffected by size ownership
	main, alt     history
	savedMain     *savedMainGrid
	wrap          *wrapTracker
	decstr        bool
	resetLink     bool
	setLink       *uv.Link
	internalLink  bool
	rawLink       uv.Link
	decodedLink   uv.Link
	edSeen        bool
	risSeen       bool
	boundaryAlt   bool
	streamEpoch   uint64
	top, bottom   int
	mouseTrack    ansi.DECMode // active harness mouse tracking mode: 0, 9, 1000, 1002, or 1003
	mouseEncoding ansi.DECMode // active harness mouse encoding mode: 0, 1005, 1006, or 1015
	mouseChanged  bool         // harness changed or reset mouse modes; reconcile opted-in capture
	focusChanged  bool         // raw primary disabled ?1004 or reset; restore at ground
	appFocusMode  bool         // harness requested DEC ?1004 focus reporting
	appFocus      int8         // last focus state forwarded to harness: 0 unknown, 1 in, -1 out
	holdExpired   bool         // abandoned incomplete non-sync escape timed out for passive hold
	erasing       bool
	active        *viewer // last typing/resized/promoted physical terminal; never stolen by focus/click
	nextFocusSeq  uint64  // monotonic counter for physical focus-in ordering
	files         fileFilter
	caps          terminalCaps
	graphics      *graphicsState
}

func newDisplay(cols, rows uint16) *display {
	d := &display{
		vt:       cvt.NewEmulator(int(cols), int(rows)),
		boundary: ansi.NewParser(),
		modes:    make(map[ansi.Mode]bool),
		wrap:     newWrapTracker(int(cols), int(rows)),
	}
	d.bottom = int(rows)
	d.setupHistory()
	d.setupGraphics()
	d.boundary.SetDataSize(max(capsMaxDataSize, maxLinkURLLen+maxLinkParamsLen+16))
	// RIS and screen switches discard the emulator's dirty-line list.
	d.boundary.SetHandler(ansi.Handler{
		HandleOsc: func(cmd int, data []byte) {
			if cmd != 8 {
				d.caps.handleOsc(cmd, data, len(d.viewers) > 0)
				return
			}
			parts := bytes.SplitN(data, []byte{';'}, 3)
			if len(parts) != 3 {
				d.resetLink = true
				d.setLink = nil
				return
			}
			link := sanitizeLink(uv.Link{Params: string(parts[1]), URL: string(parts[2])})
			if link.URL == "" {
				d.resetLink = true
				d.setLink = nil
				return
			}
			if strings.IndexByte(link.URL, ';') >= 0 {
				cp := link
				d.setLink = &cp
				d.resetLink = false
			} else {
				d.setLink = nil
				d.resetLink = false
			}
		},
		HandleEsc: func(cmd ansi.Cmd) {
			d.caps.handleEsc(cmd)
			if cmd.Final() == 'c' {
				d.reset, d.mouseChanged, d.syncing = true, true, false
				d.resetLink, d.setLink = false, nil
				d.mouseTrack, d.mouseEncoding = 0, 0
				d.focusChanged, d.appFocusMode, d.appFocus = true, false, 0
				d.boundaryAlt = false
				if cmd.Prefix() == 0 && cmd.Intermediate() == 0 {
					d.risSeen = true
				}
			}
		},
		HandleCsi: func(cmd ansi.Cmd, params ansi.Params) {
			d.caps.handleCsi(cmd, params, len(d.viewers) > 0)
			if cmd.Prefix() == 0 && cmd.Intermediate() == 0 && cmd.Final() == 'J' {
				d.edSeen = true
				return
			}
			if cmd.Prefix() == 0 && cmd.Intermediate() == '!' && cmd.Final() == 'p' {
				d.decstr = true
				d.mouseChanged, d.focusChanged, d.appFocusMode, d.appFocus = true, true, false, 0
				d.mouseTrack, d.mouseEncoding = 0, 0
				return
			}
			if cmd.Prefix() == '?' && cmd.Intermediate() == 0 && (cmd.Final() == 'h' || cmd.Final() == 'l') {
				on := cmd.Final() == 'h'
				for _, raw := range params {
					if raw.HasMore() {
						continue
					}
					p := raw.Param(-1)
					if p < 0 {
						continue
					}
					switch ansi.DECMode(p) {
					case ansi.ModeAltScreen, ansi.ModeAltScreenSaveCursor:
						d.boundaryAlt = on
					case ansi.ModeSynchronizedOutput:
						d.syncing = on
					case ansi.ModeFocusEvent:
						d.focusChanged = !on
						if d.appFocusMode != on {
							d.appFocusMode = on
							d.appFocus = 0
						}
					case ansi.ModeMouseX10, ansi.ModeMouseNormal, ansi.ModeMouseButtonEvent, ansi.ModeMouseAnyEvent:
						m := ansi.DECMode(p)
						if on {
							d.mouseTrack = m
						} else if d.mouseTrack == m {
							d.mouseTrack = 0
						}
						d.mouseChanged = true
					case ansi.DECMode(1005), ansi.ModeMouseExtSgr, ansi.DECMode(1015):
						m := ansi.DECMode(p)
						if on {
							d.mouseEncoding = m
						} else if d.mouseEncoding == m {
							d.mouseEncoding = 0
						}
						d.mouseChanged = true
					}
				}
			}
		},
		HandleDcs: func(cmd ansi.Cmd, params ansi.Params, data []byte) {
			d.caps.handleDcs(cmd, params, data, len(d.viewers) > 0)
		},
		HandleApc: func(data []byte) {
			d.caps.handleApc(data, len(d.viewers) > 0)
		},
	})
	d.vt.SetCallbacks(cvt.Callbacks{
		AltScreen: func(on bool) {
			d.reset = true
			d.alt = history{}
			d.top, d.bottom = 0, d.vt.Height()
			d.graphicsAltScreen(on)
		},
		EnableMode: func(mode ansi.Mode) {
			switch mode {
			case ansi.ModeCursorKeys, ansi.ModeBracketedPaste:
				d.modes[mode] = true
			}
		},
		DisableMode: func(mode ansi.Mode) {
			delete(d.modes, mode)
		},
	})
	// Emulator replies must be drained (its input pipe is synchronous),
	// never injected alongside replies from real attached terminals.
	go io.Copy(io.Discard, d.vt)
	return d
}

func (d *display) text() string {
	d.Lock()
	defer d.Unlock()
	return d.vt.String()
}

// Pan in steps rather than shifting the whole screen on every keystroke
// near the right margin. Keep the canonical cursor inside the viewport.
func follow(start, cursor, span, limit int) int {
	if cursor < start || cursor >= start+span {
		start = cursor - span*3/4
	}
	return max(0, min(start, limit-span))
}

// Scroll just far enough to keep the prompt visible as output grows.
func followY(start, cursor, span, limit int) int {
	if cursor < start {
		start = cursor
	} else if cursor >= start+span {
		start = cursor - span + 1
	}
	return max(0, min(start, limit-span))
}

func (d *display) rowOccupied(y, left, right int) bool {
	for x := left; x < right; x++ {
		c := d.vt.CellAt(x, y)
		if c.Width > 0 && x+c.Width <= right && (c.Content != " " || !c.Style.IsZero() || decodeDisplayLink(c.Link).URL != "") {
			return true
		}
	}
	return false
}

func (d *display) lastNonEmptyRow() int {
	for y := d.vt.Height() - 1; y >= 0; y-- {
		if d.rowOccupied(y, 0, d.vt.Width()) {
			return y
		}
	}
	return -1
}

func (d *display) positionedMain() bool {
	s := &d.wrap.scrs[0]
	return !d.vt.IsAltScreen() && s.positioned && !d.wrap.originMode && !d.wrap.leftRightMargin &&
		s.top == 0 && s.bottom == d.vt.Height() && s.left == 0 && s.right == d.vt.Width() &&
		(d.graphics == nil || !d.graphics.hasActivePlacements() && len(d.graphics.images) == 0)
}

func (d *display) scrollingMain() bool {
	return d.main.scrolled && d.positionedMain()
}

func (d *display) bottomAnchored(pos uv.Position, hidden bool) bool {
	bottom := d.vt.Height() - 1
	return d.scrollingMain() && (!hidden && pos.Y == bottom || d.rowOccupied(bottom, 0, d.vt.Width()))
}

// Keep projected viewports stable. Passive physical terminals stay left-anchored
// and track bottom content growth without shaking on visible cursor sweeps, while
// Web/legacy projections retain cursor following for small panes.
func (d *display) viewportOrigin(v *viewer, pos uv.Position, hidden, projected, full bool) uv.Position {
	cols, rows := int(v.cols), int(v.rows)
	w, h := d.vt.Width(), d.vt.Height()
	if !projected || !v.viewport && cols >= w && rows >= h {
		return uv.Position{}
	}
	if v.viewport {
		if rows > h && d.wrap.scrs[0].bottomPrompt && d.positionedMain() {
			return uv.Pos(0, h-rows)
		}
		if rows > h && d.bottomAnchored(pos, hidden) {
			return uv.Pos(0, -min(rows-h, d.main.liveRows()))
		}
		if rows >= h {
			return uv.Position{}
		}
		origin := uv.Pos(0, max(0, min(v.origin.Y, h-rows)))
		last := d.lastNonEmptyRow()
		if last >= 0 {
			if full || last < rows || last >= origin.Y+rows || last < origin.Y {
				origin.Y = max(0, last-rows+1)
			}
		} else if full || origin.Y > 0 || !hidden && pos.Y < origin.Y {
			origin.Y = 0
		}
		if !hidden && pos.Y > last && pos.Y >= origin.Y+rows {
			origin.Y = max(0, pos.Y-rows+1)
		}
		return origin
	}
	origin := v.origin
	if !hidden {
		origin.X = follow(origin.X, pos.X, cols, w)
	} else {
		origin.X = max(0, min(origin.X, w-cols))
	}
	if rows >= h {
		origin.Y = 0
		return origin
	}
	origin.Y = min(origin.Y, h-rows)
	// An editing cursor can sit above the status bar. On attachment, fit
	// both if possible. After that, only follow actual growth below the crop.
	if full || hidden {
		last := d.lastNonEmptyRow()
		if last >= 0 && (full || last > v.lastRow || last < origin.Y) {
			origin.Y = max(0, last-rows+1)
		}
		v.lastRow = last
	}
	if hidden {
		return origin
	}
	origin.Y = followY(origin.Y, pos.Y, rows, h)
	if origin.Y > 0 {
		origin.Y = d.followOutput(origin, pos, v, full)
	}
	return origin
}

// A TUI can write above its prompt and return the cursor to the same cell.
// Bring those rows into the crop, but never pan past the editing cursor.
// Check the grid on snapshots and cursor returns too: a redraw and its final
// cursor movement can arrive in separate PTY reads.
func (d *display) followOutput(origin, pos uv.Position, v *viewer, full bool) int {
	rows := int(v.rows)
	touched := d.vt.Touched()
	right := min(d.vt.Width(), origin.X+int(v.cols))
	// A full redraw also touches scrollback above the crop. Don't trade
	// a visible footer for old text when the reply already fills the view.
	bottom := origin.Y + rows - 1
	if bottom > pos.Y && origin.Y < pos.Y && d.rowOccupied(bottom, origin.X, right) &&
		d.rowOccupied(origin.Y, origin.X, right) {
		return origin.Y
	}
	for y := max(0, pos.Y-rows+1); y < origin.Y; y++ {
		if !full && pos.Y >= v.cursor.Y && (y >= len(touched) || touched[y] == nil) {
			continue
		}
		for x := origin.X; x < right; x++ {
			c := d.vt.CellAt(x, y)
			if c.Width > 0 && x+c.Width <= right && c.Content != " " {
				return y
			}
		}
	}
	return origin.Y
}

func (d *display) rowContinues(y, bottom int, canWrap bool, main *savedMainGrid) (int, bool) {
	if !canWrap || y < 0 || y+1 >= bottom {
		return 0, false
	}
	if main != nil {
		width := len(main.lines[y].cells)
		return width, canHistoryContinue(main.lines[y], width, main.lines[y+1], main.cols)
	}
	rw := d.wrap.rowAt(y)
	if !rw.wrapped {
		return 0, false
	}
	cols := d.vt.Width()
	target := int(rw.wrapCols)
	if target <= 0 || target > cols {
		return 0, false
	}
	next := d.vt.CellAt(0, y+1)
	if next == nil || next.Width <= 0 || next.Width > cols {
		return 0, false
	}
	if target == cols {
		return cols, true
	}
	// Early wrap due to a wide glyph that did not fit at column target.
	if next.Width > 1 && target+next.Width > cols {
		return target, true
	}
	return 0, false
}

func renderStreamRowFingerprint(buf *bytes.Buffer, line uv.Line, cols int) int {
	if buf.Cap() > 64<<10 {
		*buf = bytes.Buffer{}
	} else {
		buf.Reset()
	}
	var style uv.Style
	var link uv.Link
	at := 0
	for i := 0; i < len(line); {
		c := &line[i]
		if c.Width <= 0 {
			i++
			continue
		}
		if at+c.Width > cols {
			break
		}
		writeCell(buf, &style, &link, c)
		at += c.Width
		i = nextCellIndex(line, i)
	}
	writeLink(buf, &link, uv.Link{})
	if !style.IsZero() {
		buf.WriteString("\x1b[0m")
	}
	return at
}

func (v *viewer) ensureStreamCacheLen(n int) {
	if cap(v.streamIDs) < n {
		grown := make([]streamRowID, n)
		copy(grown, v.streamIDs)
		v.streamIDs = grown
	} else if len(v.streamIDs) < n {
		v.streamIDs = v.streamIDs[:n]
	}
	if cap(v.lines) < n {
		grown := make([][]byte, n)
		copy(grown, v.lines)
		v.lines = grown
	} else if len(v.lines) < n {
		v.lines = v.lines[:n]
	}
	if cap(v.wrapped) < n {
		grown := make([]bool, n)
		copy(grown, v.wrapped)
		v.wrapped = grown
	} else if len(v.wrapped) < n {
		v.wrapped = v.wrapped[:n]
	}
}

func (v *viewer) resetStreamState() {
	v.streamActive = false
	v.streamIDs = nil
	v.streamRing.release()
	v.streamBuf = bytes.Buffer{}
}

// paintStreamBody projects normal main-screen streamed text independently at
// the passive viewer's own width and height without cropping readable text,
// shifting sideways, emitting ED2, or cloning unchanged row fingerprints.
// Incremental downward growth pushes newly scrolled wrapped rows cleanly into
// the viewer's native terminal scrollback within a strictly bounded row/cell budget.
func (d *display) paintStreamBody(b *bytes.Buffer, v *viewer, full, cleared bool, pos uv.Position, hidden bool) (cx, cy int, cursorOff bool) {
	cols, rows := int(v.cols), int(v.rows)
	if cols <= 0 || rows <= 0 {
		return 0, 0, true
	}
	haveWant := !full && v.streamActive && v.streamEpoch == d.streamEpoch && len(v.streamIDs) > 0
	var wantKey uint64
	if haveWant {
		wantKey = v.streamIDs[0].lineKey
	}
	maxRows := rows
	if v.seedHistory || !full && v.streamActive && v.streamEpoch == d.streamEpoch {
		maxRows = rows + maxNativeScroll
	}
	curIdx, curX, hasCur := d.buildStreamVisuals(&v.streamRing, cols, rows, maxRows, wantKey, haveWant, pos, hidden)
	allCount := v.streamRing.count
	visStart := max(0, allCount-rows)
	visCount := allCount - visStart
	if v.seedHistory {
		v.writeNativeHistory(b, visStart, func(i int) historyLine {
			row := v.streamRing.at(i)
			return historyLine{cells: row.cells, wrapped: row.wrapped}
		})
	}

	if allCount == 0 {
		cx, cy, cursorOff = 0, 0, false
	} else if !hasCur || curIdx < visStart || curIdx >= visStart+rows {
		cx, cy, cursorOff = 0, 0, true
	} else {
		cx = max(0, min(curX, cols-1))
		cy = curIdx - visStart
		cursorOff = false
	}

	matchIdx := -1
	if !full && v.streamActive && v.streamEpoch == d.streamEpoch {
		if len(v.streamIDs) == 0 {
			if v.streamRing.baseTotal() == 0 && allCount <= maxNativeScroll {
				matchIdx = 0
			}
		} else {
			for i := range allCount {
				if v.streamRing.at(i).id == v.streamIDs[0] {
					if shift := visStart - i; shift >= 0 && shift <= maxNativeScroll {
						matchIdx = i
					}
					break
				}
			}
		}
	}

	prevLen := len(v.streamIDs)
	if matchIdx >= 0 && visStart-matchIdx > 0 {
		shift := visStart - matchIdx
		firstDirty := allCount
		for idx := matchIdx; idx < allCount; idx++ {
			screenRow := idx - matchIdx
			if screenRow >= prevLen {
				firstDirty = idx
				break
			}
			row := v.streamRing.at(idx)
			wantWrap := idx+1 < allCount && canStreamRowContinue(row, v.streamRing.at(idx+1), cols)
			if v.streamIDs[screenRow] != row.id || v.wrapped[screenRow] != wantWrap {
				firstDirty = idx
				break
			}
			renderStreamRowFingerprint(&v.streamBuf, row.cells, cols)
			if !bytes.Equal(v.lines[screenRow], v.streamBuf.Bytes()) {
				firstDirty = idx
				break
			}
		}
		emitFrom := firstDirty
		for emitFrom > matchIdx && canStreamRowContinue(v.streamRing.at(emitFrom-1), v.streamRing.at(emitFrom), cols) {
			emitFrom--
		}
		if emitFrom < allCount {
			curRow := emitFrom - matchIdx
			var style uv.Style
			var link uv.Link
			scrolled := false
			for k := emitFrom; k < allCount; k++ {
				row := v.streamRing.at(k)
				continued := k > emitFrom && canStreamRowContinue(v.streamRing.at(k-1), row, cols)
				if !continued {
					writeLink(b, &link, uv.Link{})
					if !style.IsZero() {
						b.WriteString("\x1b[0m")
						style = uv.Style{}
					}
					if k == emitFrom {
						if curRow >= rows {
							b.WriteString(ansi.CursorPosition(1, rows))
							b.WriteString("\r\n")
							curRow = rows - 1
							scrolled = true
						} else {
							b.WriteString(ansi.CursorPosition(1, curRow+1))
							b.WriteString("\x1b[K")
						}
					} else if curRow+1 < rows {
						curRow++
						b.WriteString(ansi.CursorPosition(1, curRow+1))
						b.WriteString("\x1b[K")
					} else {
						b.WriteString("\r\n")
						scrolled = true
					}
				} else {
					if curRow+1 < rows {
						curRow++
					} else {
						scrolled = true
					}
				}
				line := row.cells
				at := 0
				for ci := 0; ci < len(line); {
					c := &line[ci]
					if c.Width <= 0 {
						ci++
						continue
					}
					if at+c.Width > cols {
						break
					}
					writeCell(b, &style, &link, c)
					at += c.Width
					ci = nextCellIndex(line, ci)
				}
				nextContinues := k+1 < allCount && canStreamRowContinue(row, v.streamRing.at(k+1), cols)
				if nextContinues {
					if at < cols {
						writeLink(b, &link, uv.Link{})
						if !style.IsZero() {
							b.WriteString("\x1b[0m")
							style = uv.Style{}
						}
						b.WriteString("\x1b[K")
					}
				} else {
					writeLink(b, &link, uv.Link{})
					if !style.IsZero() {
						b.WriteString("\x1b[0m")
						style = uv.Style{}
					}
					if at < cols && (!scrolled || continued) {
						b.WriteString("\x1b[K")
					}
				}
			}
			writeLink(b, &link, uv.Link{})
			if !style.IsZero() {
				b.WriteString("\x1b[0m")
			}
		}
		// Rotate unchanged row fingerprints in place without copying or cloning;
		// only re-fingerprint newly revealed or modified tail rows.
		cleanEnd := max(0, min(visCount, min(firstDirty-visStart, prevLen-shift)))
		v.ensureStreamCacheLen(max(visCount, prevLen))
		for r := range cleanEnd {
			v.lines[r], v.lines[r+shift] = v.lines[r+shift], v.lines[r]
		}
		for r := cleanEnd; r < visCount; r++ {
			renderStreamRowFingerprint(&v.streamBuf, v.streamRing.at(visStart+r).cells, cols)
			v.lines[r] = append(v.lines[r][:0], v.streamBuf.Bytes()...)
		}
		for r := range visCount {
			row := v.streamRing.at(visStart + r)
			v.streamIDs[r] = row.id
			v.wrapped[r] = r+1 < visCount && canStreamRowContinue(row, v.streamRing.at(visStart+r+1), cols)
		}
		v.streamIDs = v.streamIDs[:visCount]
		v.lines = v.lines[:visCount]
		v.wrapped = v.wrapped[:visCount]
		v.streamActive = true
		v.streamEpoch = d.streamEpoch
		return cx, cy, cursorOff
	}

	inPlaceAll := full || matchIdx < 0
	v.ensureStreamCacheLen(visCount)
	for y := 0; y < visCount; {
		runEnd := y
		for runEnd+1 < visCount && canStreamRowContinue(v.streamRing.at(visStart+runEnd), v.streamRing.at(visStart+runEnd+1), cols) {
			runEnd++
		}
		if !inPlaceAll {
			same := true
			for r := y; r <= runEnd; r++ {
				row := v.streamRing.at(visStart + r)
				if r >= prevLen || v.streamIDs[r] != row.id || v.wrapped[r] != (r < runEnd) {
					same = false
					break
				}
				renderStreamRowFingerprint(&v.streamBuf, row.cells, cols)
				if !bytes.Equal(v.lines[r], v.streamBuf.Bytes()) {
					same = false
					break
				}
			}
			if same {
				y = runEnd + 1
				continue
			}
		}
		var style uv.Style
		var link uv.Link
		for r := y; r <= runEnd; r++ {
			row := v.streamRing.at(visStart + r)
			continued := r > y
			if !continued {
				b.WriteString(ansi.CursorPosition(1, r+1))
				if !cleared {
					b.WriteString("\x1b[0m\x1b[K")
				}
			}
			line := row.cells
			at := 0
			for ci := 0; ci < len(line); {
				c := &line[ci]
				if c.Width <= 0 {
					ci++
					continue
				}
				if at+c.Width > cols {
					break
				}
				writeCell(b, &style, &link, c)
				at += c.Width
				ci = nextCellIndex(line, ci)
			}
			if r < runEnd {
				if at < cols && !cleared {
					writeLink(b, &link, uv.Link{})
					if !style.IsZero() {
						b.WriteString("\x1b[0m")
						style = uv.Style{}
					}
					b.WriteString("\x1b[K")
				}
			} else {
				writeLink(b, &link, uv.Link{})
				if !style.IsZero() {
					b.WriteString("\x1b[0m")
					style = uv.Style{}
				}
				if continued && !cleared && at < cols {
					b.WriteString("\x1b[K")
				}
			}
			renderStreamRowFingerprint(&v.streamBuf, line, cols)
			v.streamIDs[r] = row.id
			v.lines[r] = append(v.lines[r][:0], v.streamBuf.Bytes()...)
			v.wrapped[r] = r < runEnd
		}
		y = runEnd + 1
	}
	v.streamIDs = v.streamIDs[:visCount]
	v.lines = v.lines[:visCount]
	v.wrapped = v.wrapped[:visCount]
	v.streamActive = true
	v.streamEpoch = d.streamEpoch
	if !cleared && (inPlaceAll || prevLen > visCount) && visCount < rows {
		b.WriteString(ansi.CursorPosition(1, visCount+1))
		b.WriteString("\x1b[0m\x1b[J")
	}
	return cx, cy, cursorOff
}

// Only the first terminal sees raw controls and answers device queries.
// Project other viewers from the live grid, never replaying OSC, DCS or
// partial sequences. Redraw whole damaged lines: insert/delete and wide
// character edits can affect cells beyond the emulator's dirty span.
func (d *display) paint(v *viewer, full bool) {
	if v.history != nil {
		if full {
			d.paintHistoryWithGraphics(v)
		}
		return
	}
	d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
	d.applyWrapBreaks()
	projected := v != d.viewers[0]
	reconcile := v.syncModes
	if reconcile {
		full = true
	}
	pos := d.vt.CursorPosition()
	hidden := d.vt.CursorHidden()
	streamMode := projected && v.viewport && d.canReflowStream()
	var origin uv.Position
	if !streamMode {
		origin = d.viewportOrigin(v, pos, hidden, projected, full)
	}
	prevAlt, alt := v.alt, d.vt.IsAltScreen()
	altChanged := prevAlt != alt
	bottom := min(d.vt.Height(), origin.Y+int(v.rows))
	rowsVisible := bottom - origin.Y
	prevRows := len(v.lines)
	leftStream := !streamMode && v.streamActive
	if leftStream {
		v.resetStreamState()
		v.lines = nil
		v.wrapped = nil
		prevRows = int(v.rows)
	}
	if !streamMode && !leftStream && projected && prevRows != rowsVisible && (prevRows == 0 || !v.viewport) {
		full = true
	}
	panned := !streamMode && projected && origin != v.origin
	full = full || altChanged || !projected && origin != v.origin
	scanAll := full || panned || leftStream || v.resync || (projected && prevRows != rowsVisible)
	v.resync = false
	inPlace := full && v.viewport
	cleared := full && !inPlace
	var b bytes.Buffer
	if full && v.viewport {
		b.WriteByte(0x18) // cancel any incomplete native sequence before the frame
	}
	b.WriteString(ansi.SetModeSynchronizedOutput)
	start := b.Len()
	enableFocus := full && v.viewport && !v.focusMode
	const viewportModes = "\x1b[?6l\x1b[r\x1b[?7h"
	if alt && (altChanged || !v.viewport && (v.pending || reconcile)) {
		if altChanged {
			if v.linkOpen {
				b.WriteString(osc8Reset)
			}
			if v.viewport && (v.seedMain || len(v.lines) != 0) {
				if v.seedMain {
					b.WriteString(viewportModes)
				}
				d.writeSavedMain(&b, v)
			}
			d.emitMainKittyBeforeAlt(&b, v)
		}
		b.WriteString("\x1b[?1049h")
		v.caps.resetAltKitty()
	} else if !alt && (altChanged || reconcile) {
		b.WriteString("\x1b[?1049l")
		v.caps.resetAltKitty()
	}
	v.alt = alt
	prevY := v.origin.Y
	v.origin = origin
	if full && v.viewport {
		// Coordinates below are absolute, not relative to DECSTBM.
		b.WriteString(viewportModes + mouseReset)
		if enableFocus {
			b.WriteString(ansi.SetModeFocusEvent)
		}
	}
	if full {
		b.WriteString("\x1b[0m")
		if v.linkOpen {
			b.WriteString(osc8Reset)
			v.linkOpen = false
		}
		if cleared {
			b.WriteString("\x1b[2J\x1b[H")
		}
	} else if v.linkOpen {
		b.WriteString(osc8Reset)
		v.linkOpen = false
	}
	// A tall projection still shows some saved rows; a short one has
	// already scrolled past part of the live grid. Both use the same
	// sequence space, with the first grid row at main.pushed.
	topSeq := func(pushed uint64, y int) uint64 {
		if y < 0 {
			return pushed - min(pushed, uint64(-y))
		}
		// A cropped, cursor-addressed screen is not itself scrollback.
		// Include its top rows only after the main screen actually scrolls
		// in this epoch, never just because a TUI filled a taller grid.
		if !d.main.scrolled || pushed <= d.main.clearSeq {
			return pushed
		}
		return pushed + uint64(y)
	}
	end := topSeq(d.main.pushed, origin.Y)
	scrolled := false
	if v.viewport && !alt && !streamMode && (v.seedHistory || projected && !full && d.main.pushed > v.nativePushed) {
		from := max(d.main.base(), d.main.clearSeq, end-min(end, maxNativeScroll))
		if !v.seedHistory {
			// Skip prior viewport changes and rows already presented before
			// a resize. Only actual PTY scrolling can advance native history.
			from = max(from, v.nativeEnd, topSeq(v.nativePushed, prevY))
		}
		if from < end {
			scrolled = v.writeNativeHistory(&b, int(end-from), func(i int) historyLine {
				seq := from + uint64(i)
				if seq >= d.main.pushed {
					return d.row(int(seq - d.main.pushed))
				}
				line, _ := d.main.atSeq(seq)
				return line
			})
		}
	}
	var cursorOff bool
	var hideCursor bool
	if streamMode {
		if v.graphics != nil {
			// Retire this terminal's previous placements before returning to text.
			d.emitGraphics(&b, v, origin, full, reconcile, altChanged, panned)
			v.graphics = nil
		}
		cx, cy, off := d.paintStreamBody(&b, v, full, cleared, pos, hidden)
		cursorOff = off
		hideCursor = hidden || cursorOff
		if !hideCursor {
			curPos := uv.Pos(cx, cy)
			if b.Len() > start || full || curPos != v.streamCursor || v.hidden != hideCursor {
				b.WriteString(ansi.CursorPosition(cx+1, cy+1))
				v.streamCursor = curPos
				v.cursor = pos
			}
		}
	} else {
		if !projected {
			v.resetStreamState()
			v.lines = nil
			v.wrapped = nil
		} else if full || len(v.lines) == 0 || !v.viewport {
			if len(v.lines) != rowsVisible {
				v.lines = make([][]byte, rowsVisible)
				v.wrapped = make([]bool, rowsVisible)
			}
		} else if len(v.lines) != rowsVisible {
			if len(v.lines) > rowsVisible {
				v.lines = v.lines[:rowsVisible]
				v.wrapped = v.wrapped[:rowsVisible]
			} else {
				v.lines = append(v.lines, make([][]byte, rowsVisible-len(v.lines))...)
				v.wrapped = append(v.wrapped, make([]bool, rowsVisible-len(v.wrapped))...)
			}
		}
		if d.prepareGraphicsPaint(v, origin, full, reconcile, altChanged, panned) {
			scanAll = true
		}
		lastRow := d.writeGridRows(&b, v, origin, full || scrolled, scanAll || scrolled, nil)
		if !cleared && (full || prevRows > rowsVisible) && rowsVisible < int(v.rows) {
			b.WriteString(ansi.CursorPosition(1, rowsVisible+1))
			b.WriteString("\x1b[0m\x1b[J")
			lastRow = -1
		}
		cursorOff = projected && v.viewport && (pos.X < origin.X || pos.X >= origin.X+int(v.cols) || pos.Y < origin.Y || pos.Y >= origin.Y+int(v.rows))
		hideCursor = hidden || cursorOff
		if d.emitGraphics(&b, v, origin, full, reconcile, altChanged, panned) {
			lastRow = -1
			if projected && hideCursor {
				v.cursor = uv.Pos(-1, -1)
			}
		}
		if !projected || !hideCursor {
			if b.Len() > start || panned || pos != v.cursor || v.hidden != hideCursor {
				cx := max(0, min(pos.X-origin.X, int(v.cols)-1))
				cy := max(0, min(pos.Y-origin.Y, int(v.rows)-1))
				if lastRow >= 0 && pos.Y == lastRow+1 && pos.X == origin.X && cx == 0 && cy == lastRow-origin.Y+1 {
					b.WriteString("\r\n")
				} else {
					b.WriteString(ansi.CursorPosition(cx+1, cy+1))
				}
				v.cursor = pos
			}
		}
	}
	if full || hideCursor != v.hidden {
		v.hidden = hideCursor
		if v.hidden {
			b.WriteString("\x1b[?25l")
		} else {
			b.WriteString("\x1b[?25h")
		}
	}
	// Mirror keyboard modes, not mouse coordinates relative to a cropped grid.
	// Mirror actual harness mouse mode and encoding deterministically only on
	// the live foreground owner where coordinates match the PTY grid.
	// Physical viewport terminals keep DEC ?1004 focus reporting enabled via
	// v.focusMode without toggling it off/on during promotions or repaints.
	if v == d.viewers[0] {
		if v.viewport {
			b.WriteString("\x1b[?1l\x1b[?2004l")
			if d.top != 0 || d.bottom != d.vt.Height() {
				b.WriteString(ansi.SetTopBottomMargins(d.top+1, d.bottom))
				b.WriteString(ansi.CursorPosition(pos.X+1, pos.Y+1))
			}
		}
		if d.modes[ansi.ModeCursorKeys] {
			b.WriteString(ansi.SetMode(ansi.ModeCursorKeys))
		}
		if d.modes[ansi.ModeBracketedPaste] {
			b.WriteString(ansi.SetMode(ansi.ModeBracketedPaste))
		}
		if !v.viewport && d.appFocusMode {
			b.WriteString(ansi.SetMode(ansi.ModeFocusEvent))
		}
		if d.mouseTrack != 0 {
			b.WriteString(d.appMouseSeq())
			v.wheelActive = false
		} else if v.viewport && v.wheelCapture {
			b.WriteString(wheelMode)
			v.wheelActive = true
		} else {
			b.WriteString(d.appMouseSeq())
			v.wheelActive = false
		}
	} else {
		set := func(mode ansi.Mode, current *bool) {
			on := d.modes[mode]
			if on != *current || full && (on || v.viewport || reconcile) {
				if on {
					b.WriteString(ansi.SetMode(mode))
				} else {
					b.WriteString(ansi.ResetMode(mode))
				}
				*current = on
			}
		}
		set(ansi.ModeCursorKeys, &v.cursorKeys)
		set(ansi.ModeBracketedPaste, &v.paste)
		if full && v.viewport {
			if v.wheelCapture {
				b.WriteString(wheelMode)
				v.wheelActive = true
			} else {
				v.wheelActive = false
			}
		}
	}
	d.emitTerminalCaps(&b, v, full)
	v.syncModes = false
	if b.Len() > start { // empty frames are reserved for input acknowledgements
		b.WriteString(ansi.ResetModeSynchronizedOutput)
		d.appendStartupQueries(&b, v, full)
		if projected && v.canDeferProjected() {
			if !v.out.push(b.Bytes()) {
				v.alt = prevAlt
				v.syncModes = true
				d.graphicsMarkDesynced(v)
				v.out.markDirty()
				return
			}
			if full {
				v.out.clearDirty()
			}
		} else {
			if full {
				v.out.clearDirty()
			}
			v.enqueue(b.Bytes())
		}
		if enableFocus {
			v.focusMode = true
		}
		v.seedMain = false
		v.seedHistory = false
	}
	v.nativePushed = d.main.pushed
	// A resize may temporarily hide or expose rows above the grid.
	// Only advance the saved boundary for actual history, not a new crop.
	if scrolled || streamMode {
		v.nativeEnd = max(v.nativeEnd, end)
	}
}

func (d *display) writeGridRows(b *bytes.Buffer, v *viewer, origin uv.Position, full, scanAll bool, main *savedMainGrid) int {
	width, height := d.vt.Width(), d.vt.Height()
	if main != nil {
		width, height = main.cols, len(main.lines)
	}
	right := min(width, origin.X+int(v.cols))
	bottom := min(height, origin.Y+int(v.rows))
	canWrap := origin.X == 0 && int(v.cols) == width && (v.viewport || d.wrap.autoWrap)
	projected := main != nil || v != d.viewers[0]
	cleared := full && !v.viewport
	touched := d.vt.Touched()
	lastRow := -1
	type rowSpan struct{ start, end int }
	var spansBuf [8]rowSpan
	spans := spansBuf[:0]
	for y := origin.Y; y < bottom; {
		runEnd := y
		for {
			if _, ok := d.rowContinues(runEnd, bottom, canWrap, main); !ok {
				break
			}
			runEnd++
		}
		if !scanAll {
			dirty := false
			for r := y; r <= runEnd; r++ {
				row := r - origin.Y
				wantWrap := r < runEnd
				if damage := max(0, r); damage < len(touched) && touched[damage] != nil || projected && v.wrapped[row] != wantWrap {
					dirty = true
					break
				}
			}
			if !dirty {
				y = runEnd + 1
				continue
			}
		}
		runBefore := b.Len()
		spans = spans[:0]
		// Clear continuation rows before drawing so erases never split a link.
		if !cleared && runEnd > y {
			b.WriteString("\x1b[0m")
			for cr := y + 1; cr <= runEnd; cr++ {
				b.WriteString(ansi.CursorPosition(1, cr-origin.Y+1))
				b.WriteString("\x1b[K")
			}
		}
		var style uv.Style
		var link uv.Link
		for r := y; r <= runEnd; r++ {
			row := r - origin.Y
			continued := r > y
			if !continued {
				b.WriteString(ansi.CursorPosition(1, row+1))
				if !cleared {
					b.WriteString("\x1b[0m\x1b[K")
				}
			}
			body := b.Len()
			at := origin.X
			rowLimit := right
			var saved uv.Line
			if r < 0 {
				if -r <= d.main.liveRows() {
					line, _ := d.main.atSeq(d.main.pushed - uint64(-r))
					saved = line.cells
				}
				rowLimit = min(rowLimit, len(saved))
			} else if main != nil {
				saved = main.lines[r].cells
				rowLimit = min(rowLimit, len(saved))
			}
			if r < runEnd {
				if target, ok := d.rowContinues(r, bottom, canWrap, main); ok {
					rowLimit = min(target, right)
				}
			}
			for x := origin.X; x < rowLimit; x++ {
				var c *uv.Cell
				if r < 0 || main != nil {
					c = &saved[x]
				} else {
					c = d.vt.CellAt(x, r)
				}
				if c.Width == 0 || x+c.Width > rowLimit {
					continue
				}
				cLink := d.cellLink(c.Link)
				if c.Content == " " && c.Style.IsZero() && cLink.IsZero() && (!continued || x != origin.X) {
					continue
				}
				if x > at {
					writeLink(b, &link, uv.Link{})
					if continued && !cleared {
						if !style.IsZero() {
							b.WriteString("\x1b[0m")
							style = uv.Style{}
						}
						for range x - at {
							b.WriteByte(' ')
						}
					} else if x-at < 8 && style.IsZero() {
						b.WriteString("       "[:x-at])
					} else {
						b.WriteString(ansi.CursorPosition(x-origin.X+1, row+1))
					}
				}
				writeCellLink(b, &style, &link, c, cLink)
				at = x + c.Width
			}
			if r < runEnd {
				target, _ := d.rowContinues(r, bottom, canWrap, main)
				if at < target {
					writeLink(b, &link, uv.Link{})
					if !style.IsZero() {
						b.WriteString("\x1b[0m")
						style = uv.Style{}
					}
					for range target - at {
						b.WriteByte(' ')
					}
				}
			} else {
				writeLink(b, &link, uv.Link{})
				if !style.IsZero() {
					b.WriteString("\x1b[0m")
					style = uv.Style{}
				}
			}
			spans = append(spans, rowSpan{start: body, end: b.Len()})
		}
		// A clear-and-repaint touches every row even for a spinner tick.
		// Compare the final, cropped logical run, not intermediate grid damage.
		if projected {
			same := !full
			if same {
				for i, sp := range spans {
					row := y - origin.Y + i
					if row >= len(v.lines) || v.wrapped[row] != (y+i < runEnd) || !bytes.Equal(b.Bytes()[sp.start:sp.end], v.lines[row]) {
						same = false
						break
					}
				}
			}
			if same {
				b.Truncate(runBefore)
			}
			if same || main != nil {
				y = runEnd + 1
				continue
			}
			for i, sp := range spans {
				row := y - origin.Y + i
				v.lines[row] = append(v.lines[row][:0], b.Bytes()[sp.start:sp.end]...)
				v.wrapped[row] = y+i < runEnd
			}
		}
		if !full {
			lastRow = runEnd
		} else if cleared && y == runEnd && spans[0].start == spans[0].end {
			b.Truncate(runBefore)
		}
		if b.Len() > runBefore {
			d.noteGraphicsPaintedRows(v, y-origin.Y, runEnd-origin.Y)
		}
		y = runEnd + 1
	}
	return lastRow
}

func (d *display) appMouseSeq() string {
	var seq string
	if d.mouseTrack != 0 {
		seq += ansi.SetMode(d.mouseTrack)
	}
	if d.mouseEncoding != 0 {
		seq += ansi.SetMode(d.mouseEncoding)
	}
	return seq
}

func (d *display) toggleWheelCapture(v *viewer) {
	d.Lock()
	defer d.Unlock()
	if !v.viewport || !slices.Contains(d.viewers, v) {
		return
	}
	v.wheelCapture = !v.wheelCapture
	if v.pending {
		return
	}
	primary := len(d.viewers) > 0 && d.viewers[0] == v
	if v.history == nil && (d.syncing || d.boundary.State() != parser.GroundState) {
		if primary {
			d.mouseChanged = true
		} else {
			v.syncModes = true
			if v.canDeferProjected() {
				v.out.markDirty()
			} else {
				v.pending = true
			}
		}
		return
	}
	var seq []byte
	if v.history != nil || !primary {
		if v.wheelCapture {
			seq = []byte(mouseReset + wheelMode)
			v.wheelActive = true
		} else {
			seq = []byte(mouseReset)
			v.wheelActive = false
		}
	} else if d.mouseTrack != 0 {
		if !v.wheelActive {
			return
		}
		seq = []byte(mouseReset + d.appMouseSeq())
		v.wheelActive = false
	} else if v.wheelCapture {
		seq = []byte(mouseReset + wheelMode)
		v.wheelActive = true
	} else {
		seq = []byte(mouseReset + d.appMouseSeq())
		v.wheelActive = false
	}
	if !primary && v.history == nil && v.canDeferProjected() {
		if !v.out.push(seq) {
			v.syncModes = true
			v.out.markDirty()
		}
		return
	}
	v.enqueue(seq)
}

func (d *display) output(data []byte) {
	d.Lock()
	defer d.Unlock()
	for len(data) > 0 {
		d.hasOutput = true
		n := d.writeGridWithGraphics(data)
		d.publish(d.files.filter(data[:n]))
		data = data[n:]
	}
}

func (d *display) needsProjection() bool {
	for i, v := range d.viewers {
		if v.viewport && v.history == nil && (i != 0 || v.pending) {
			return true
		}
	}
	return false
}

const (
	syncIdleTimeout = time.Second
	syncMaxHold     = 30 * time.Second
)

func (d *display) ensureSyncTimerLocked() {
	if d.syncTimer == nil {
		d.syncDeadline = time.Now().Add(syncMaxHold)
		d.armSyncTimerLocked(syncIdleTimeout)
	}
}

func (d *display) armSyncTimerLocked(wait time.Duration) {
	seq := d.syncSeq
	var timer *time.Timer
	timer = time.AfterFunc(wait, func() {
		d.Lock()
		defer d.Unlock()
		if d.syncTimer != timer {
			return
		}
		if d.syncSeq != seq {
			if rem := time.Until(d.syncDeadline); rem > 0 {
				d.armSyncTimerLocked(min(syncIdleTimeout, rem))
				return
			}
		}
		d.syncTimer = nil
		d.syncing = false
		d.wrap.syncing = false
		d.holdExpired = true
		d.publish(nil)
	})
	d.syncTimer = timer
}

// The responder must still receive native controls, including queries,
// immediately. Only project a synchronized update or split ANSI sequence once
// its cursor and all damaged rows are final. Bound the hold if omitted.
func (d *display) publish(data []byte) {
	ground := d.boundary.State() == parser.GroundState
	if ground {
		d.holdExpired = false
		s := &d.wrap.scrs[0]
		if !d.syncing && !s.bottomPrompt && s.redrawY > 0 && s.redrawY == d.wrap.rows-1 && s.y == s.redrawY &&
			s.rows[s.y].positioned && !d.vt.CursorHidden() && d.positionedMain() && d.rowOccupied(s.y, 0, d.vt.Width()) {
			s.bottomPrompt = true
			s.promptRows = d.wrap.rows
		}
	}
	holdProjection := !ground && !d.holdExpired && d.needsProjection()
	if d.syncing || holdProjection {
		if len(data) > 0 {
			d.syncSeq++
		}
		d.ensureSyncTimerLocked()
	} else if d.syncTimer != nil {
		d.syncTimer.Stop()
		d.syncTimer = nil
	}
	restoreMouse := ground && d.mouseChanged
	restoreFocus := ground && d.focusChanged
	if ground {
		d.mouseChanged = false
		d.focusChanged = false
	}
	// Probe once for the entire chunk, after applying any status-line
	// change but before publishing raw bytes or a projected repaint.
	var id string
	checked := false
	for i, v := range d.viewers {
		if v.pid == 0 && d.outputID != nil {
			if !checked {
				id, checked = d.outputID(), true
			}
			if !v.acceptsID(id) {
				continue
			}
		}
		if v.history != nil {
			continue
		}
		if v.pending {
			// Do not leak a suffix to a terminal that missed its prefix.
			if !d.syncing && (ground || d.holdExpired && v.viewport && len(data) == 0) {
				if i != 0 && v.canDeferProjected() && v.out.busy() {
					v.syncModes = true
					v.out.markDirty()
				} else {
					d.paint(v, true)
				}
				v.pending = i == 0 && !ground
			}
		} else if i == 0 {
			v.alt = d.vt.IsAltScreen()
			raw := bytes.Clone(data)
			if v.viewport && ground {
				wantWheel := v.wheelCapture && d.mouseTrack == 0
				if wantWheel {
					if !v.wheelActive || restoreMouse {
						raw = append(raw, mouseReset...)
						raw = append(raw, wheelMode...)
						v.wheelActive = true
					}
				} else if v.wheelActive {
					raw = append(raw, mouseReset...)
					raw = append(raw, d.appMouseSeq()...)
					v.wheelActive = false
				}
			}
			if v.viewport {
				if restoreFocus {
					raw = append(raw, ansi.SetModeFocusEvent...)
					v.focusMode = true
				} else if d.focusChanged {
					v.focusMode = false
				}
			}
			if ground && !v.alt {
				raw = d.appendMainKittyIfDesynced(raw, v)
			}
			if len(raw) > 0 {
				if d.wrap.sawLink {
					v.linkOpen = true
				}
				v.enqueue(raw)
			}
			if ground {
				v.nativeEnd = d.main.pushed
				v.caps.syncLivePrimary(&d.caps)
				d.syncLivePrimaryGraphics(v)
			}
		} else if !d.syncing && (!v.viewport || ground || d.holdExpired) {
			if v.canDeferProjected() && v.out.busy() {
				if d.reset {
					v.syncModes = true
				} else {
					v.resync = true
				}
				v.out.markDirty()
			} else {
				d.paint(v, d.reset)
			}
		}
	}
	if !d.syncing && !holdProjection {
		d.reset = false
		clear(d.vt.Touched())
		d.graphicsClearPlacedNow()
	}
}

// Web and relay clients are bound to one ID. Clear it under the display
// lock so even a queued request stays revoked if that ID later returns.
func (v *viewer) acceptsID(id string) bool {
	if v.id != "" && v.id != id {
		v.id = ""
		v.conn.Close()
	}
	return v.id != ""
}

func (d *display) clients() ([]int, []string) {
	d.Lock()
	defer d.Unlock()
	var pids []int
	sources := []string{} // distinguish a supported empty set from a legacy reply
	for _, v := range d.physical {
		if terminalPID(v.pid) {
			pids = append(pids, v.pid)
			if v.popup != "" {
				sources = append(sources, v.popup)
			}
		}
	}
	return pids, sources
}

func (d *display) size(master *os.File, cols, rows uint16, leftAnchor bool) error {
	if d.vt.Width() == int(cols) && d.vt.Height() == int(rows) {
		return nil
	}
	if err := pty.Setsize(master, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		return err
	}
	if d.savedMain != nil && d.vt.IsAltScreen() {
		d.savedMain.resized = true
		d.savedMain.leftAnchor = leftAnchor
	}
	d.resizeGrid(int(cols), int(rows), leftAnchor, nil)
	return nil
}

func (d *display) setGridRow(y int, line uv.Line) {
	width := d.vt.Width()
	for x := 0; x < width; {
		c := uv.EmptyCell
		if x < len(line) && line[x].Width > 0 && x+line[x].Width <= width {
			c = line[x]
		}
		d.vt.SetCell(x, y, &c)
		x += c.Width
	}
}

func gridCropTop(rows, cursorY, last int, hidden bool) int {
	if hidden || last > cursorY && last-cursorY < rows {
		cursorY = last
	}
	return max(0, cursorY+1-rows)
}

func (d *display) resizeGrid(cols, rows int, leftAnchor bool, saved *savedMainGrid) {
	d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
	d.applyWrapBreaks()
	if d.canReflowStream() && cols != d.vt.Width() && d.gridAtBoundary() {
		d.reflowMainGrid(cols, rows)
		d.graphicsResize(cols, rows, 0, 0)
		return
	}
	// cvt truncates the bottom and right on shrink. Preserve bottom content
	// and any visible active prompt in the retained area first, including on
	// headless reattach when no application redraw is forthcoming. Physical
	// viewport terminals stay left-anchored (never pan horizontally on shrink).
	pos := d.vt.CursorPosition()
	hidden := d.vt.CursorHidden()
	var last int
	if saved != nil && leftAnchor {
		last = saved.last
	} else {
		last = d.lastNonEmptyRow()
	}
	main := &d.wrap.scrs[0]
	promptRows, redrawY := main.promptRows, main.redrawY
	keepPrompt := leftAnchor && promptRows > 0 && d.positionedMain()
	keepHistory := d.vt.IsAltScreen() || leftAnchor && d.scrollingMain()
	grow := 0
	if rows > d.vt.Height() && leftAnchor && d.gridAtBoundary() && d.bottomAnchored(pos, hidden) {
		grow = min(d.main.liveRows(), rows-d.vt.Height())
	}
	dy := gridCropTop(rows, pos.Y, last, hidden)
	dx := 0
	if !hidden && !leftAnchor {
		dx = max(0, pos.X+1-cols)
	}
	if dx != 0 || dy != 0 {
		h := d.activeHistory()
		for y := range dy {
			h.push(d.row(y))
		}
		for y := range min(rows, d.vt.Height()-dy) {
			for x := 0; x < min(cols, d.vt.Width()-dx); {
				c := *d.vt.CellAt(x+dx, y+dy)
				if c.Width == 0 || x+c.Width > cols {
					c = uv.EmptyCell
				}
				d.vt.SetCell(x, y, &c)
				x += c.Width
			}
		}
	}
	d.vt.Resize(cols, rows)
	if grow > 0 {
		cur := d.vt.CursorPosition()
		_, _ = d.vt.WriteString("\x1b[H" + ansi.InsertLine(grow) + ansi.CursorPosition(cur.X+1, cur.Y+grow+1))
		for y := grow - 1; y >= 0; y-- {
			line, _ := d.main.popTail()
			d.setGridRow(y, line.cells)
		}
	} else if dy != 0 && d.gridAtBoundary() {
		newY := max(0, min(pos.Y-dy, rows-1))
		if cur := d.vt.CursorPosition(); cur.Y != newY {
			_, _ = d.vt.WriteString(ansi.CursorPosition(cur.X+1, newY+1))
		}
	}
	d.graphicsResize(cols, rows, dx, dy)
	d.syncWrapAfterResize(keepHistory)
	if keepPrompt && redrawY >= dy && promptRows+grow-dy <= rows {
		main.promptRows = promptRows + grow - dy
		main.redrawY = redrawY + grow - dy
	}
	d.top, d.bottom = 0, rows
}

func (d *display) join(c *net.UnixConn, pid int, req request, master *os.File) (*viewer, error) {
	d.Lock()
	defer d.Unlock()
	// Output can advance between the control check and this snapshot.
	if pid == 0 && d.outputID != nil && d.outputID() != req.ID {
		return nil, errStale
	}
	cols, rows := dimensions(req.Cols, req.Rows)
	if req.Cols == 0 || req.Rows == 0 {
		cols, rows = uint16(d.vt.Width()), uint16(d.vt.Height())
	}
	viewport := pid != 0 && req.Viewport
	var q *viewerQueue
	if viewport {
		q = newTerminalQueue()
	} else {
		q = newViewerQueue()
	}
	v := &viewer{conn: c, display: d, id: req.ID, pid: pid, cols: cols, rows: rows, out: q, done: make(chan struct{}), viewport: viewport}
	v.seedMain = viewport && d.vt.IsAltScreen()
	v.seedHistory = viewport && !v.seedMain
	v.popup = req.PopupSource
	v.intent.filterScroll = true
	d.viewers = append(d.viewers, v)
	if len(d.viewers) == 1 {
		d.caps.claimFirstResponder(v)
	}
	if err := d.layout(master, v, len(d.viewers) == 1, false); err != nil {
		if d.caps.startupOwner == v {
			d.caps.discardStartupQueries()
		}
		d.viewers = slices.Delete(d.viewers, len(d.viewers)-1, len(d.viewers))
		return nil, err
	}
	if pid != 0 {
		d.physical = append(d.physical, v)
	}
	return v, nil
}

func (d *display) refresh(v *viewer) {
	if v.history == nil && (d.syncing || v.viewport && len(d.gridPrefix) != 0 && !d.holdExpired) {
		v.pending = true
		v.out.clearDirty()
		d.ensureSyncTimerLocked()
		return
	}
	if v != d.viewers[0] && v.history == nil && v.canDeferProjected() && v.out.busy() {
		v.syncModes = true
		v.pending = d.boundary.State() != parser.GroundState
		v.out.markDirty()
		return
	}
	v.pending = d.boundary.State() != parser.GroundState
	d.paint(v, true)
}

// Only the active native terminal drives the raw PTY size, including splits.
// Focus/click events, passive joins, and unfocused background resizes never
// steal ownership or resize the PTY. On disconnect, prefer the most recently
// focused remaining physical terminal before MRU fallback. Web/legacy primaries
// retain their negotiated raw stream and size contract.
func (d *display) layout(master *os.File, changed *viewer, promote, redrawOwner bool) error {
	owner := d.viewers[0]
	best := 0
	if d.active != nil {
		best, owner = slices.Index(d.viewers, d.active), d.active
	} else if promote && owner.viewport {
		var bestSeq uint64
		found := false
		for i, v := range d.viewers {
			if v.viewport && v.focused && (!found || v.focusSeq > bestSeq) {
				best, owner = i, v
				bestSeq = v.focusSeq
				found = true
			}
		}
		if found {
			d.active = owner
		}
	}
	resized := d.vt.Width() != int(owner.cols) || d.vt.Height() != int(owner.rows)
	if err := d.size(master, owner.cols, owner.rows, owner.viewport); err != nil {
		return err
	}
	var prev *viewer
	if best != 0 {
		prev = d.viewers[0]
		prev.caps.paste5522.drop()
		if prev.caps.inOSC52 {
			prev.caps.osc52Discard = true
			prev.caps.osc52Buf = nil
		}
		copy(d.viewers[1:best+1], d.viewers[:best])
		d.viewers[0] = owner
	}
	for i, v := range d.viewers {
		if v.history != nil && v != changed {
			continue
		}
		// An already-attached live primary owns the raw PTY stream directly:
		// avoid emitting a synthetic snapshot of the pre-SIGWINCH grid on
		// in-place resize, while still redrawing history resizes, promotions,
		// and ownership transfers (and preserving legacy primary behavior).
		if i == 0 && !promote && (!v.viewport || best == 0 && !redrawOwner) {
			continue
		}
		if v == changed || resized || (best != 0 && (v == owner || v == prev)) || promote && i == 0 {
			d.refresh(v)
		}
	}
	return nil
}

func (d *display) anyPhysicalFocusedLocked() bool {
	for _, v := range d.viewers {
		if v.viewport && v.focused {
			return true
		}
	}
	return false
}

func (d *display) resize(v *viewer, master *os.File, cols, rows uint16) error {
	d.Lock()
	defer d.Unlock()
	if cols == 0 || rows == 0 {
		return nil // transiently hidden or minimized terminal
	}
	cols, rows = dimensions(cols, rows)
	if cols == v.cols && rows == v.rows {
		return nil
	}
	v.cols, v.rows = cols, rows
	wasHistory := v.history != nil
	if wasHistory {
		v.scrollBy(0)
	}
	// Distinguish genuine native resize/zoom/fullscreen on the focused
	// physical terminal from unfocused background resizes and bare focus clicks.
	promoting := len(d.viewers) > 0 && d.viewers[0] != v && v.viewport && d.viewers[0].viewport &&
		!wasHistory && v.focused && (!d.viewers[0].focused || v.focusSeq > d.viewers[0].focusSeq)
	prevActive := d.active
	oldW, oldH := d.vt.Width(), d.vt.Height()
	if promoting {
		d.active = v
	}
	if err := d.layout(master, v, false, wasHistory && v == d.viewers[0]); err != nil {
		if promoting {
			d.active = prevActive
		}
		return err
	}
	if promoting && len(d.viewers) > 0 && d.viewers[0] == v && d.vt.Width() == oldW && d.vt.Height() == oldH {
		d.markGraphicsRedrawLocked(v)
	}
	return nil
}

func (d *display) leave(v *viewer, master *os.File) {
	_, _ = d.leaveSync(v, master)
}

func (d *display) finish() {
	d.Lock()
	for _, v := range d.viewers {
		v.writing = false
	}
	if d.syncTimer != nil {
		d.syncTimer.Stop()
		d.syncTimer = nil
	}
	if d.syncing || d.boundary.State() != parser.GroundState {
		d.syncing = false
		d.holdExpired = true
		d.publish(nil)
	}
	for _, v := range d.viewers {
		if v.history != nil || (!v.syncModes && !v.resync && !v.pending) {
			continue
		}
		if v.pid == 0 && d.outputID != nil && !v.acceptsID(d.outputID()) {
			continue
		}
		full := v.syncModes || v.pending
		v.pending = false
		v.out.clearDirty()
		d.paint(v, full)
	}
	viewers := d.viewers
	d.viewers = nil
	for _, v := range viewers {
		v.out.finish()
	}
	d.Unlock()
	deadline := time.After(250 * time.Millisecond)
	for _, v := range viewers {
		select {
		case <-v.done:
		case <-deadline:
			return
		}
	}
}
