//go:build darwin || linux

package broker

import (
	"bytes"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

// Rows are immutable so a viewer may hold its place while the ring wraps.
// Only the current grid needs copying when a viewer starts browsing.
const (
	historyLimit     = 2000
	osc8Reset        = "\x1b]8;;\x1b\\"
	maxLinkURLLen    = 4096
	maxLinkParamsLen = 512
	maxWrapClusters  = 4096
	maxGraphemeCap   = 256
	maxScrolledCap   = 512
	maxNativeScroll  = 256
	maxScrollWrapped = historyLimit * 4
)

type historyLine struct {
	cells      uv.Line
	wrapped    bool
	positioned bool
}

type history struct {
	lines    []historyLine
	head     int
	count    int
	pushed   uint64
	clearSeq uint64
	scrolled bool
}

func (h *history) base() uint64 {
	return h.pushed - uint64(h.count)
}

func (h *history) push(line historyLine) {
	if h.count < historyLimit {
		if len(h.lines) < historyLimit && h.head == 0 {
			h.lines = append(h.lines, line)
		} else {
			if len(h.lines) < historyLimit {
				grown := make([]historyLine, historyLimit)
				h.copyOut(grown)
				h.lines = grown
				h.head = 0
			}
			h.lines[(h.head+h.count)%len(h.lines)] = line
		}
		h.count++
		h.pushed++
		return
	}
	h.lines[h.head] = line
	h.head = (h.head + 1) % historyLimit
	h.pushed++
}

func (h *history) copyOut(dst []historyLine) {
	if h.count == 0 {
		return
	}
	if h.head+h.count <= len(h.lines) {
		copy(dst, h.lines[h.head:h.head+h.count])
		return
	}
	n := copy(dst, h.lines[h.head:])
	copy(dst[n:], h.lines[:h.head+h.count-len(h.lines)])
}

func (h *history) appendAll(dst []historyLine) []historyLine {
	if h.count == 0 {
		return dst
	}
	if h.head+h.count <= len(h.lines) {
		return append(dst, h.lines[h.head:h.head+h.count]...)
	}
	dst = append(dst, h.lines[h.head:]...)
	return append(dst, h.lines[:h.head+h.count-len(h.lines)]...)
}

func (h *history) atSeq(seq uint64) (historyLine, bool) {
	base := h.base()
	if seq < base || seq >= h.pushed {
		return historyLine{}, false
	}
	idx := (h.head + int(seq-base)) % len(h.lines)
	return h.lines[idx], true
}

func (h *history) popTail() (historyLine, bool) {
	if h.count == 0 || h.pushed <= h.clearSeq {
		return historyLine{}, false
	}
	idx := (h.head + h.count - 1) % len(h.lines)
	line := h.lines[idx]
	h.lines[idx] = historyLine{}
	h.count--
	h.pushed--
	if h.head == 0 {
		h.lines = h.lines[:h.count]
	}
	return line, true
}

func (h *history) peekTail() (historyLine, bool) {
	if h.count == 0 {
		return historyLine{}, false
	}
	idx := (h.head + h.count - 1) % len(h.lines)
	return h.lines[idx], true
}

// breakWrap clears soft-wrap continuation on the most recent saved row so
// subsequent screen clears or non-wrap rewrites never glue unrelated rows.
func (h *history) breakWrap() {
	if h.count == 0 {
		return
	}
	idx := (h.head + h.count - 1) % len(h.lines)
	h.lines[idx].wrapped = false
}

func (h *history) markClear() {
	h.clearSeq = h.pushed
	h.scrolled = false
	h.breakWrap()
}

func (h *history) liveRows() int {
	return int(h.pushed - max(h.base(), h.clearSeq))
}

// sanitizeLink validates an OSC 8 hyperlink before storing or emitting it.
// Per the OSC 8 specification, params and URI bytes must stay in printable
// 7-bit ASCII (0x20-0x7E) so no C0, DEL, C1, or invalid UTF-8 bytes can break
// out of OSC framing or inject terminal controls; params must also exclude ';'.
// Only safe navigable URI schemes (http, https, file, mailto) are retained so
// projected terminals, scrollback, and browser views never emit executable or
// script links (e.g. javascript:, data:, vbscript:).
func sanitizeLink(l uv.Link) uv.Link {
	if l.URL == "" || len(l.URL) > maxLinkURLLen || len(l.Params) > maxLinkParamsLen {
		return uv.Link{}
	}
	for i := 0; i < len(l.URL); i++ {
		b := l.URL[i]
		if b <= 0x20 || b > 0x7e {
			return uv.Link{}
		}
	}
	for i := 0; i < len(l.Params); i++ {
		b := l.Params[i]
		if b < 0x20 || b > 0x7e || b == ';' {
			return uv.Link{}
		}
	}
	u, err := url.Parse(l.URL)
	if err != nil {
		return uv.Link{}
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https":
		if u.Opaque != "" || u.Host == "" || !strings.HasPrefix(strings.ToLower(l.URL), scheme+"://") {
			return uv.Link{}
		}
	case "file":
		if u.Opaque != "" || u.User != nil || !strings.HasPrefix(strings.ToLower(l.URL), "file://") || !strings.HasPrefix(u.Path, "/") {
			return uv.Link{}
		}
		for i := 0; i < len(u.Host); i++ {
			ch := u.Host[i]
			ok := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '.' || ch == '-' || ch == '_'
			if !ok {
				return uv.Link{}
			}
		}
	case "mailto":
		if u.Opaque == "" {
			return uv.Link{}
		}
	default:
		return uv.Link{}
	}
	return l
}

// decodeDisplayLink restores literal semicolons from display's internal
// cvt-safe sentinel (0x7f) before re-validating via sanitizeLink. Untrusted
// raw 0x7f bytes are blocked from entering d.vt by RegisterOscHandler(8).
func decodeDisplayLink(l uv.Link) uv.Link {
	if strings.IndexByte(l.URL, 0x7f) >= 0 {
		l.URL = strings.ReplaceAll(l.URL, "\x7f", ";")
	}
	return sanitizeLink(l)
}

// Adjacent cells share a destination. Parse it once, not once per glyph per
// frame. Keep only the last nonempty link, even across a stream repaint.
func (d *display) cellLink(raw uv.Link) uv.Link {
	if raw.URL == "" {
		return uv.Link{}
	}
	if raw != d.rawLink {
		d.rawLink, d.decodedLink = raw, decodeDisplayLink(raw)
	}
	return d.decodedLink
}

func isEmptyDisplayCell(c *uv.Cell) bool {
	return c.Width == 1 && c.Content == " " && c.Style.IsZero() && decodeDisplayLink(c.Link).URL == ""
}

type rowWrap struct {
	wrapped    bool
	positioned bool
	erased     bool
	wrapCols   uint16
}

type wrapScreen struct {
	rows           []rowWrap
	x, y           int
	savedX, savedY int
	top, bottom    int
	left, right    int
	hasContent     bool
	positioned     bool
	maxY           int
	redrawY        int
	promptRows     int
	bottomPrompt   bool
}

// wrapTracker mirrors cvt's cursor, margin, erase, scroll, and DECAWM wrap
// transitions to retain exact soft-wrap continuation metadata that cvt v1.0.1
// does not export. It never guesses continuation from row fullness alone.
type wrapTracker struct {
	cols, rows       int
	scrs             [2]wrapScreen
	alt              bool
	parser           *ansi.Parser
	tabstops         *uv.TabStops
	autoWrap         bool
	originMode       bool
	lineFeedNewLine  bool
	leftRightMargin  bool
	syncing          bool
	atPhantom        bool
	grapheme         []byte
	clusterWidths    map[string]int
	lastChar         rune
	scrolledMain     []rowWrap
	scrolledMainHead int
	scrolledAlt      []rowWrap
	scrolledAltHead  int
	breakMainBefore  bool
	breakAltBefore   bool
	clearedMain      bool
	sawLink          bool
}

func newWrapTracker(cols, rows int) *wrapTracker {
	w := &wrapTracker{
		cols:     cols,
		rows:     rows,
		parser:   ansi.NewParser(),
		tabstops: uv.DefaultTabStops(cols),
		autoWrap: true,
	}
	w.scrs[0] = newWrapScreen(cols, rows)
	w.scrs[1] = newWrapScreen(cols, rows)
	w.scrs[1].positioned = true
	w.parser.SetDataSize(1)
	w.parser.SetHandler(ansi.Handler{
		Print:     w.handlePrint,
		Execute:   w.handleExecute,
		HandleCsi: w.handleCsi,
		HandleEsc: w.handleEsc,
		HandleOsc: w.handleOsc,
		HandleDcs: func(ansi.Cmd, ansi.Params, []byte) { w.flushGrapheme() },
		HandleApc: func([]byte) { w.flushGrapheme() },
		HandlePm:  func([]byte) { w.flushGrapheme() },
		HandleSos: func([]byte) { w.flushGrapheme() },
	})
	return w
}

func newWrapScreen(cols, rows int) wrapScreen {
	return wrapScreen{
		rows:   make([]rowWrap, max(0, rows)),
		bottom: max(0, rows),
		right:  max(0, cols),
		maxY:   -1,
	}
}

func (w *wrapTracker) scr() *wrapScreen {
	if w.alt {
		return &w.scrs[1]
	}
	return &w.scrs[0]
}

func (w *wrapTracker) fullWidth() bool {
	s := w.scr()
	return s.left == 0 && s.right == w.cols
}

func (w *wrapTracker) rowAt(y int) rowWrap {
	s := w.scr()
	if y < 0 || y >= len(s.rows) {
		return rowWrap{}
	}
	return s.rows[y]
}

func (w *wrapTracker) clearRowWrap(y int) {
	s := w.scr()
	if y >= 0 && y < len(s.rows) {
		s.rows[y].wrapped = false
		s.rows[y].wrapCols = 0
	}
}

func (w *wrapTracker) breakPrevWrap(y int) {
	if y > 0 {
		w.clearRowWrap(y - 1)
		return
	}
	if y != 0 {
		return
	}
	if w.alt {
		if len(w.scrolledAlt) > w.scrolledAltHead {
			w.scrolledAlt[len(w.scrolledAlt)-1].wrapped = false
		} else {
			w.breakAltBefore = true
		}
		return
	}
	if len(w.scrolledMain) > w.scrolledMainHead {
		w.scrolledMain[len(w.scrolledMain)-1].wrapped = false
	} else {
		w.breakMainBefore = true
	}
}

func (w *wrapTracker) popScrolledMain() rowWrap {
	if w.scrolledMainHead >= len(w.scrolledMain) {
		return rowWrap{}
	}
	rw := w.scrolledMain[w.scrolledMainHead]
	w.scrolledMainHead++
	return rw
}

func (w *wrapTracker) popScrolledAlt() rowWrap {
	if w.scrolledAltHead >= len(w.scrolledAlt) {
		return rowWrap{}
	}
	rw := w.scrolledAlt[w.scrolledAltHead]
	w.scrolledAltHead++
	return rw
}

func (w *wrapTracker) resetScrolled() {
	if cap(w.scrolledMain) > maxScrolledCap {
		w.scrolledMain = nil
	} else {
		w.scrolledMain = w.scrolledMain[:0]
	}
	w.scrolledMainHead = 0
	if cap(w.scrolledAlt) > maxScrolledCap {
		w.scrolledAlt = nil
	} else {
		w.scrolledAlt = w.scrolledAlt[:0]
	}
	w.scrolledAltHead = 0
}

func (w *wrapTracker) resetGrapheme() {
	if cap(w.grapheme) > maxGraphemeCap {
		w.grapheme = nil
	} else {
		w.grapheme = w.grapheme[:0]
	}
}

// sync reconciles tracker dimensions when cvt resizes outside writeGrid.
// Changing dimensions clears wrap bits conservatively rather than guessing,
// while preserving main-screen cursor-positioned provenance.
func (w *wrapTracker) sync(cols, rows int, alt bool) {
	if w.cols != cols || w.rows != rows {
		prevMainPos := w.scrs[0].positioned
		prevMainContent := w.scrs[0].hasContent
		w.cols, w.rows = cols, rows
		w.scrs[0] = newWrapScreen(cols, rows)
		w.scrs[0].positioned = prevMainPos
		w.scrs[0].hasContent = prevMainContent
		if prevMainPos {
			for i := range w.scrs[0].rows {
				w.scrs[0].rows[i].positioned = true
			}
		}
		w.scrs[1] = newWrapScreen(cols, rows)
		w.scrs[1].positioned = true
		w.tabstops = uv.DefaultTabStops(cols)
		w.atPhantom = false
		w.resetGrapheme()
		w.resetScrolled()
		w.breakMainBefore = true
		w.breakAltBefore = true
	}
	w.alt = alt
}

func (w *wrapTracker) reconcile(pos uv.Position, alt bool) {
	w.alt = alt
	s := w.scr()
	if s.x != pos.X || s.y != pos.Y {
		s.x, s.y = pos.X, pos.Y
		w.atPhantom = false
	}
	w.resetScrolled()
}

// isolatedRune mirrors cvt's non-combining fast path for common TUI chrome and
// CJK/Hangul ranges that always form standalone single-rune grapheme clusters.
func isolatedRune(r rune) bool {
	switch {
	case r >= 0x2500 && r <= 0x259F: // Box Drawing, Block Elements
		return true
	case r >= 0x2800 && r <= 0x28FF: // Braille Patterns
		return true
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0xAC00 && r <= 0xD7A3: // Hangul Syllables
		return true
	}
	return false
}

func (w *wrapTracker) clusterWidth(cluster []byte) int {
	if width, ok := w.clusterWidths[string(cluster)]; ok {
		return width
	}
	_, width := ansi.FirstGraphemeCluster(cluster, ansi.GraphemeWidth)
	if len(w.clusterWidths) < maxWrapClusters {
		if w.clusterWidths == nil {
			w.clusterWidths = make(map[string]int)
		}
		w.clusterWidths[string(cluster)] = width
	}
	return width
}

func (w *wrapTracker) printSingleCluster(cluster []byte) {
	if len(cluster) == 1 && cluster[0] >= 0x20 && cluster[0] < 0x7f {
		w.handleCell(1, rune(cluster[0]))
		return
	}
	w.handleCell(w.clusterWidth(cluster), 0)
}

func (w *wrapTracker) write(p []byte) {
	for i := 0; i < len(p); {
		if w.parser.State() == parser.GroundState {
			if b := p[i]; b >= 0x20 && b < 0x7f {
				j := i + 1
				for j < len(p) && p[j] >= 0x20 && p[j] < 0x7f {
					j++
				}
				w.printASCII(p[i:j])
				i = j
				continue
			} else if b >= 0xc2 && b <= 0xf4 {
				if r, n := utf8.DecodeRune(p[i:]); n > 1 {
					w.handlePrint(r)
					i += n
					continue
				}
			}
		}
		w.parser.Advance(p[i])
		i++
	}
	w.flushGrapheme()
}

func (w *wrapTracker) printASCII(run []byte) {
	w.flushGrapheme()
	last := len(run) - 1
	if last > 0 {
		w.printASCIICells(run[:last])
	}
	w.grapheme = append(w.grapheme[:0], run[last])
}

func (w *wrapTracker) printASCIICells(chars []byte) {
	if w.cols <= 0 || w.rows <= 0 || len(chars) == 0 {
		return
	}
	s := w.scr()
	if !w.autoWrap || s.top != 0 || s.bottom != w.rows || !w.fullWidth() {
		s.positioned = true
	}
	s.hasContent = true
	for i := 0; i < len(chars); {
		if !w.atPhantom && s.x > 0 && s.x < w.cols-1 {
			if s.y > s.maxY {
				s.maxY = s.y
			}
			if s.positioned && s.y >= 0 && s.y < len(s.rows) {
				s.rows[s.y].positioned = true
			}
			step := min(len(chars)-i, w.cols-1-s.x)
			s.x += step
			i += step
			continue
		}
		w.handleCell(1, rune(chars[i]))
		i++
	}
	w.lastChar = rune(chars[len(chars)-1])
}

func (w *wrapTracker) handlePrint(r rune) {
	if r >= 0x20 && r < 0x7f {
		if len(w.grapheme) == 1 && w.grapheme[0] >= 0x20 && w.grapheme[0] < 0x7f {
			w.handleCell(1, rune(w.grapheme[0]))
			w.grapheme = append(w.grapheme[:0], byte(r))
			return
		}
		w.flushGrapheme()
	} else if isolatedRune(r) && len(w.grapheme) > 0 {
		if prev, n := utf8.DecodeRune(w.grapheme); n == len(w.grapheme) && (prev >= 0x20 && prev < 0x7f || isolatedRune(prev)) {
			w.printSingleCluster(w.grapheme)
			w.grapheme = utf8.AppendRune(w.grapheme[:0], r)
			return
		}
	}
	w.grapheme = utf8.AppendRune(w.grapheme, r)
}

func (w *wrapTracker) flushGrapheme() {
	if len(w.grapheme) == 0 {
		return
	}
	if _, n := utf8.DecodeRune(w.grapheme); n == len(w.grapheme) {
		w.printSingleCluster(w.grapheme)
		w.resetGrapheme()
		return
	}
	graphemes := w.grapheme
	for len(graphemes) > 0 {
		cluster, width := ansi.FirstGraphemeCluster(graphemes, ansi.GraphemeWidth)
		if len(cluster) == 0 {
			break
		}
		var r rune
		if width == 1 && len(cluster) == 1 {
			r = rune(cluster[0])
		}
		w.handleCell(width, r)
		graphemes = graphemes[len(cluster):]
	}
	w.resetGrapheme()
}

func (w *wrapTracker) handleCell(width int, r rune) {
	if w.cols <= 0 || w.rows <= 0 {
		return
	}
	s := w.scr()
	if !w.autoWrap || s.top != 0 || s.bottom != w.rows || !w.fullWidth() {
		s.positioned = true
	}
	wrappedHere := false
	if w.atPhantom && w.autoWrap {
		if w.fullWidth() && s.y >= 0 && s.y < len(s.rows) {
			s.rows[s.y] = rowWrap{wrapped: true, positioned: s.rows[s.y].positioned || s.positioned, wrapCols: uint16(w.cols)}
		}
		w.index(false)
		s.x = 0
		wrappedHere = true
	}
	if width > 1 && s.x > 0 && s.x < w.cols && s.x+width > w.cols {
		if w.autoWrap {
			if w.fullWidth() && s.y >= 0 && s.y < len(s.rows) {
				s.rows[s.y] = rowWrap{wrapped: true, positioned: s.rows[s.y].positioned || s.positioned, wrapCols: uint16(s.x)}
			}
			w.index(false)
			s.x = 0
			wrappedHere = true
		} else {
			s.x = max(0, w.cols-width)
		}
	}
	if !wrappedHere && s.x == 0 {
		w.breakPrevWrap(s.y)
	}
	if s.x+max(width, 1) >= w.cols {
		w.clearRowWrap(s.y)
	}
	s.hasContent = true
	if s.y > s.maxY {
		s.maxY = s.y
	}
	if s.positioned && s.y >= 0 && s.y < len(s.rows) {
		s.rows[s.y].positioned = true
	}
	if width == 1 && r != 0 {
		w.lastChar = r
	}
	w.atPhantom = w.autoWrap && s.x+max(width, 1) >= w.cols
	if !w.atPhantom {
		s.x = min(w.cols-1, s.x+width)
	}
}

func (w *wrapTracker) setCursor(x, y int, margins bool) {
	if w.cols <= 0 || w.rows <= 0 {
		return
	}
	s := w.scr()
	if !margins {
		y = max(0, min(y, w.rows-1))
		x = max(0, min(x, w.cols-1))
	} else {
		y = max(s.top, min(s.top+y, s.bottom-1))
		x = max(s.left, min(s.left+x, s.right-1))
	}
	s.x, s.y = x, y
	w.atPhantom = false
}

func (w *wrapTracker) setCursorXRaw(x int, margins bool) {
	if w.cols <= 0 {
		return
	}
	s := w.scr()
	if !margins {
		x = max(0, min(x, w.cols-1))
	} else {
		x = max(s.left, min(s.left+x, s.right-1))
	}
	s.x = x
}

func (w *wrapTracker) moveCursorRaw(dx, dy int) {
	if w.cols <= 0 || w.rows <= 0 {
		return
	}
	s := w.scr()
	minX, maxX := s.left, s.right
	if s.x < minX {
		minX = 0
	}
	if s.x >= maxX {
		maxX = w.cols
	}
	inScroll := s.x >= minX && s.x < maxX && s.y >= s.top && s.y < s.bottom
	nx, ny := s.x+dx, s.y+dy
	if inScroll {
		ny = max(s.top, min(ny, s.bottom-1))
		nx = max(minX, min(nx, maxX-1))
	} else {
		ny = max(0, min(ny, w.rows-1))
		nx = max(0, min(nx, w.cols-1))
	}
	s.x, s.y = nx, ny
}

func (w *wrapTracker) moveCursor(dx, dy int) {
	w.moveCursorRaw(dx, dy)
	w.atPhantom = false
}

func (w *wrapTracker) carriageReturn() {
	s := w.scr()
	if w.originMode {
		w.setCursor(0, s.y, true)
	} else if s.x >= s.left && s.x < s.right && s.y >= s.top && s.y < s.bottom {
		w.setCursor(s.left, s.y, false)
	} else {
		w.setCursor(0, s.y, false)
	}
}

const (
	altScrollDrop uint8 = iota
	altScrollLF
	altScrollSM
)

func (w *wrapTracker) index(fromLF bool) {
	s := w.scr()
	if s.y == s.bottom-1 && s.x >= s.left && s.x < s.right {
		mode := altScrollDrop
		if fromLF {
			mode = altScrollLF
		}
		w.deleteLines(s.top, 1, mode)
	} else if s.y < s.bottom-1 || !(s.x >= s.left && s.x < s.right && s.y >= s.top && s.y < s.bottom) {
		w.moveCursorRaw(0, 1)
	}
	w.atPhantom = false
}

func (w *wrapTracker) reverseIndex() {
	s := w.scr()
	if s.y == s.top && s.x >= s.left && s.x < s.right {
		w.insertLines(s.top, 1)
	} else {
		w.moveCursorRaw(0, -1)
	}
}

func (w *wrapTracker) nextTab(n int) {
	if w.cols <= 0 {
		return
	}
	s := w.scr()
	x := s.x
	for range n {
		ts := w.tabstops.Next(x)
		if ts <= x {
			break
		}
		x = ts
	}
	if x >= s.right {
		x = min(s.right-1, w.cols-1)
	}
	w.setCursorXRaw(x, false)
}

func (w *wrapTracker) prevTab(n int) {
	if w.cols <= 0 {
		return
	}
	s := w.scr()
	x := s.x
	leftMargin := 0
	if w.originMode {
		leftMargin = s.left
	}
	for range n {
		ts := w.tabstops.Prev(x)
		if ts >= x {
			break
		}
		x = ts
	}
	if x < leftMargin {
		x = leftMargin
	}
	w.setCursorXRaw(x, false)
}

func (w *wrapTracker) deleteLines(y, n int, altMode uint8) {
	s := w.scr()
	if n <= 0 || y < s.top || y >= s.bottom {
		return
	}
	n = min(n, s.bottom-y)
	fullW := w.fullWidth()
	if fullW && y == s.top {
		if !w.alt {
			w.scrolledMain = append(w.scrolledMain, s.rows[y:y+n]...)
		} else if altMode == altScrollSM {
			w.scrolledAlt = append(w.scrolledAlt, s.rows[y:y+n]...)
		} else if altMode == altScrollDrop {
			w.breakPrevWrap(0)
		}
	}
	if !fullW {
		clear(s.rows[y:s.bottom])
		w.breakPrevWrap(y)
		return
	}
	copy(s.rows[y:s.bottom-n], s.rows[y+n:s.bottom])
	clear(s.rows[s.bottom-n : s.bottom])
	if y == s.top && s.top == 0 && s.bottom == w.rows && s.maxY >= 0 {
		s.maxY = max(-1, s.maxY-n)
	}
	if y > 0 {
		w.clearRowWrap(y - 1)
	}
}

func (w *wrapTracker) insertLines(y, n int) {
	s := w.scr()
	if n <= 0 || y < s.top || y >= s.bottom {
		return
	}
	n = min(n, s.bottom-y)
	if !w.fullWidth() {
		clear(s.rows[y:s.bottom])
		w.breakPrevWrap(y)
		return
	}
	copy(s.rows[y+n:s.bottom], s.rows[y:s.bottom-n])
	clear(s.rows[y : y+n])
	w.clearRowWrap(s.bottom - 1)
	w.breakPrevWrap(y)
}

func (w *wrapTracker) setAlt(on bool) {
	if on == w.alt {
		return
	}
	w.alt = on
	if on {
		w.scrs[1] = newWrapScreen(w.cols, w.rows)
		w.scrs[1].positioned = true
		w.atPhantom = false
		w.breakAltBefore = true
	}
}

func (w *wrapTracker) fullReset() {
	w.scrs[0] = newWrapScreen(w.cols, w.rows)
	w.scrs[1] = newWrapScreen(w.cols, w.rows)
	w.scrs[1].positioned = true
	w.alt = false
	w.tabstops = uv.DefaultTabStops(w.cols)
	w.autoWrap = true
	w.originMode = false
	w.lineFeedNewLine = false
	w.leftRightMargin = false
	w.syncing = false
	w.atPhantom = false
	w.resetGrapheme()
	w.lastChar = 0
	w.breakMainBefore = true
	w.breakAltBefore = true
	w.clearedMain = true
}

func (s *wrapScreen) advanceRedraw(y int) {
	if y == s.redrawY && s.y == y+1 && (s.rows[y].positioned || s.rows[y].erased) {
		s.redrawY = s.y
	}
}

func (w *wrapTracker) handleExecute(b byte) {
	w.flushGrapheme()
	switch b {
	case ansi.BS:
		w.moveCursor(-1, 0)
	case ansi.HT:
		w.nextTab(1)
	case ansi.LF, ansi.VT, ansi.FF:
		s := w.scr()
		y := s.y
		w.index(true)
		if b == ansi.LF && !w.alt && s.promptRows > 0 && s.x == 0 {
			s.advanceRedraw(y)
		}
		if w.lineFeedNewLine {
			w.carriageReturn()
		}
	case ansi.CR:
		w.carriageReturn()
	case ansi.IND:
		w.index(false)
	case ansi.HTS:
		w.scr().positioned = true
		w.tabstops.Set(w.scr().x)
	case ansi.RI:
		w.scr().positioned = true
		w.reverseIndex()
	}
}

func (w *wrapTracker) handleEsc(cmd ansi.Cmd) {
	w.flushGrapheme()
	if cmd.Prefix() != 0 || cmd.Intermediate() != 0 {
		return
	}
	s := w.scr()
	switch cmd.Final() {
	case '7':
		s.positioned = true
		s.savedX, s.savedY = s.x, s.y
	case '8':
		s.positioned = true
		s.x, s.y = s.savedX, s.savedY
	case 'D':
		w.index(false)
	case 'H':
		s.positioned = true
		w.tabstops.Set(s.x)
	case 'M':
		s.positioned = true
		w.reverseIndex()
	case 'c':
		w.fullReset()
	}
}

func (w *wrapTracker) handleOsc(cmd int, _ []byte) {
	w.flushGrapheme()
	if cmd == 8 {
		w.sawLink = true
	}
}

func (w *wrapTracker) handleCsi(cmd ansi.Cmd, params ansi.Params) {
	w.flushGrapheme()
	s := w.scr()
	switch int(cmd) {
	case '@', 'P':
		w.clearRowWrap(s.y)
	case 'A':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.moveCursor(0, -n)
	case 'B':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		y := s.y
		w.moveCursor(0, n)
		if !w.alt && n == 1 {
			s.advanceRedraw(y)
		}
	case 'C':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.moveCursor(n, 0)
	case 'D':
		n, _, _ := params.Param(0, 1)
		w.moveCursor(-n, 0)
	case 'E':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.moveCursor(0, n)
		w.carriageReturn()
	case 'F':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.moveCursor(0, -n)
		w.carriageReturn()
	case 'G':
		n, _, _ := params.Param(0, 1)
		if n > 1 || w.originMode {
			s.positioned = true
		}
		w.setCursor(n-1, s.y, false)
	case 'H':
		row, _, _ := params.Param(0, 1)
		col, _, _ := params.Param(1, 1)
		if row < 1 {
			row = 1
		}
		if col < 1 {
			col = 1
		}
		if !s.hasContent && row == 1 && col == 1 && !w.originMode && !w.syncing {
			s.positioned = false
		} else {
			s.positioned = true
		}
		w.setCursor(min(w.cols-1, col-1), min(w.rows-1, row-1), w.originMode)
	case 'I':
		n, _, _ := params.Param(0, 1)
		w.nextTab(n)
	case 'J':
		n, _, _ := params.Param(0, 0)
		if n == 0 && s.y < w.rows-1 {
			s.redrawY = min(s.redrawY, s.y)
			s.bottomPrompt = false
			if s.y == 0 {
				s.promptRows = 0
			}
		} else if n == 1 || n == 2 {
			s.redrawY, s.promptRows, s.bottomPrompt = 0, 0, false
		}
		switch n {
		case 0:
			if s.y >= 0 && s.y < len(s.rows) {
				clear(s.rows[s.y:])
			}
			if s.x == 0 {
				w.breakPrevWrap(s.y)
			}
			if s.y == 0 && s.x == 0 && !w.alt {
				w.clearedMain = true
			}
			if s.y == 0 && s.x == 0 && !w.syncing {
				s.hasContent = false
				s.maxY = -1
				s.positioned = false
			} else if s.y < s.maxY || w.syncing {
				s.positioned = true
			}
		case 1:
			if s.y >= 0 && len(s.rows) > 0 {
				clear(s.rows[:min(s.y+1, len(s.rows))])
			}
			w.breakPrevWrap(0)
			s.positioned = true
		case 2:
			clear(s.rows)
			w.breakPrevWrap(0)
			s.hasContent = false
			s.maxY = -1
			if w.syncing || s.x != 0 || s.y != 0 {
				s.positioned = true
			} else {
				s.positioned = false
			}
			if !w.alt {
				w.clearedMain = true
			}
		}
	case 'K':
		n, _, _ := params.Param(0, 0)
		if (n == 2 || n == 0 && s.x == 0) && s.y >= 0 && s.y < len(s.rows) {
			s.rows[s.y].erased = true
		}
		switch n {
		case 0:
			w.atPhantom = false
			w.clearRowWrap(s.y)
			if s.x == 0 {
				w.breakPrevWrap(s.y)
			}
		case 1:
			s.positioned = true
			w.breakPrevWrap(s.y)
			if s.x >= w.cols-1 {
				w.clearRowWrap(s.y)
			}
		case 2:
			w.clearRowWrap(s.y)
			if !s.positioned && s.y >= 0 && s.y < len(s.rows) {
				s.rows[s.y].positioned = false
			}
			w.breakPrevWrap(s.y)
		}
	case 'L':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		if n > 0 && s.x >= s.left && s.x < s.right && s.y >= s.top && s.y < s.bottom {
			w.insertLines(s.y, n)
			w.setCursorXRaw(0, true)
		}
	case 'M':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		if n > 0 && s.x >= s.left && s.x < s.right && s.y >= s.top && s.y < s.bottom {
			w.deleteLines(s.y, n, altScrollSM)
			w.setCursorXRaw(0, true)
		}
	case 'S':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.deleteLines(s.top, n, altScrollSM)
	case 'T':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.insertLines(s.top, n)
	case ansi.Command('?', 0, 'W'):
		if len(params) == 1 && params[0] == 5 {
			w.tabstops = uv.DefaultTabStops(w.cols)
		}
	case ansi.Command(0, '!', 'p'):
		w.autoWrap = true
		w.originMode = false
		w.leftRightMargin = false
		w.atPhantom = false
		s.top, s.bottom = 0, w.rows
		s.left, s.right = 0, w.cols
	case 'X':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		if n <= 0 {
			n = 1
		}
		w.atPhantom = false
		if s.x+n >= w.cols {
			w.clearRowWrap(s.y)
		}
		if s.x == 0 {
			w.breakPrevWrap(s.y)
		}
	case 'Z':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.prevTab(n)
	case '`':
		n, _, _ := params.Param(0, 1)
		if n > 1 || w.originMode {
			s.positioned = true
		}
		w.setCursor(min(w.cols-1, n-1), s.y, w.originMode)
	case 'a':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.setCursor(min(w.cols-1, s.x+n), s.y, w.originMode)
	case 'b':
		if w.lastChar != 0 {
			n, _, _ := params.Param(0, 1)
			for range n {
				w.handlePrint(w.lastChar)
			}
			w.flushGrapheme()
		}
	case 'd':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.setCursor(s.x, min(w.rows-1, n-1), w.originMode)
	case 'e':
		s.positioned = true
		n, _, _ := params.Param(0, 1)
		w.setCursor(s.x, min(w.rows-1, s.y+n), w.originMode)
	case 'f':
		row, _, _ := params.Param(0, 1)
		col, _, _ := params.Param(1, 1)
		if row < 1 {
			row = 1
		}
		if col < 1 {
			col = 1
		}
		if !s.hasContent && row == 1 && col == 1 && !w.originMode && !w.syncing {
			s.positioned = false
		} else {
			s.positioned = true
		}
		w.setCursor(min(w.cols-1, col-1), min(w.rows-1, row-1), false)
	case 'g':
		s.positioned = true
		n, _, _ := params.Param(0, 0)
		switch n {
		case 0:
			w.tabstops.Reset(s.x)
		case 3:
			w.tabstops.Clear()
		}
	case 'h', 'l':
		set := cmd == 'h'
		for _, p := range params {
			if p.Param(-1) == 20 {
				w.lineFeedNewLine = set
			}
		}
	case ansi.Command('?', 0, 'h'), ansi.Command('?', 0, 'l'):
		set := int(cmd) == ansi.Command('?', 0, 'h')
		for _, p := range params {
			switch p.Param(-1) {
			case 6:
				w.originMode = set
				if set {
					s.positioned = true
				}
			case 7:
				w.autoWrap = set
				if !set {
					s.positioned = true
				}
			case 69:
				w.leftRightMargin = set
				if set {
					s.positioned = true
				}
			case 1047:
				w.setAlt(set)
				s = w.scr()
			case 1048:
				s.positioned = true
				if set {
					s.savedX, s.savedY = s.x, s.y
				} else {
					s.x, s.y = s.savedX, s.savedY
				}
			case 1049:
				if set {
					s.savedX, s.savedY = s.x, s.y
				}
				w.setAlt(set)
				s = w.scr()
			case int(ansi.ModeSynchronizedOutput):
				w.syncing = set
			}
		}
	case 'r':
		top, _, _ := params.Param(0, 1)
		if top < 1 {
			top = 1
		}
		bottom, _, _ := params.Param(1, w.rows)
		if bottom < 1 || bottom > w.rows {
			bottom = w.rows
		}
		if top != 1 || bottom != w.rows {
			s.positioned = true
		}
		if top < bottom {
			s.top, s.bottom = top-1, bottom
			w.setCursor(0, 0, w.originMode)
		}
	case 's':
		if w.leftRightMargin {
			left, _, _ := params.Param(0, 1)
			if left < 1 {
				left = 1
			}
			right, _, _ := params.Param(1, w.cols)
			if right < 1 || right > w.cols {
				right = w.cols
			}
			if left != 1 || right != w.cols {
				s.positioned = true
			}
			if left < right {
				s.left, s.right = left-1, right
				w.setCursor(0, 0, w.originMode)
			}
		} else {
			s.positioned = true
			s.savedX, s.savedY = s.x, s.y
		}
	case 'u':
		s.positioned = true
		s.x, s.y = s.savedX, s.savedY
	}
}

func makeHistoryLine(line uv.Line, rw rowWrap) historyLine {
	cells := slices.Clone(line)
	// cvt's Scrollback.pushRow treats zero-width wide placeholders as blank
	// and trims them off the end of a row. Restore any missing placeholder
	// cells so reflow never corrupts wide glyph alignment.
	if len(cells) > 0 && cells[len(cells)-1].Width > 1 {
		for range cells[len(cells)-1].Width - 1 {
			cells = append(cells, uv.Cell{})
		}
	}
	for i := range cells {
		cells[i].Link = decodeDisplayLink(cells[i].Link)
	}
	if rw.wrapped {
		target := int(rw.wrapCols)
		if target > len(cells) {
			for len(cells) < target {
				cells = append(cells, uv.EmptyCell)
			}
		} else if target > 0 && target < len(cells) {
			cells = cells[:target]
		}
		return historyLine{cells: cells, wrapped: true, positioned: rw.positioned}
	}
	end := len(cells)
	for end > 0 && isEmptyDisplayCell(&cells[end-1]) {
		end--
	}
	return historyLine{cells: cells[:end], positioned: rw.positioned}
}

func (d *display) row(y int) historyLine {
	d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
	return d.rowWithWrap(y, d.wrap.rowAt(y))
}

func (d *display) rowWithWrap(y int, rw rowWrap) historyLine {
	return d.rowWithWrapMin(y, rw, 0)
}

func (d *display) vtRowEnd(y int, rw rowWrap, minEnd int) int {
	w := d.vt.Width()
	if rw.wrapped && int(rw.wrapCols) > 0 && int(rw.wrapCols) <= w {
		return int(rw.wrapCols)
	}
	end := w
	for end > 0 && isEmptyDisplayCell(d.vt.CellAt(end-1, y)) {
		end--
	}
	if minEnd > end {
		end = min(w, minEnd)
		for end < w && d.vt.CellAt(end, y).Width == 0 {
			end++
		}
	}
	return end
}

func (d *display) rowWithWrapMin(y int, rw rowWrap, minEnd int) historyLine {
	end := d.vtRowEnd(y, rw, minEnd)
	cells := make(uv.Line, end)
	for x := range cells {
		c := *d.vt.CellAt(x, y)
		c.Link = d.cellLink(c.Link)
		cells[x] = c
	}
	wrapped := rw.wrapped && int(rw.wrapCols) > 0 && int(rw.wrapCols) <= d.vt.Width()
	return historyLine{cells: cells, wrapped: wrapped, positioned: rw.positioned}
}

func (d *display) canReflowStream() bool {
	// Inline images refer to grid coordinates, not offsets in a text stream.
	if d.graphics != nil && (d.graphics.hasActivePlacements() || len(d.graphics.images) != 0) {
		return false
	}
	if d.vt.IsAltScreen() || d.wrap.alt {
		return false
	}
	s := &d.wrap.scrs[0]
	if s.positioned || !d.wrap.autoWrap || d.wrap.originMode || d.wrap.leftRightMargin {
		return false
	}
	return s.top == 0 && s.bottom == d.vt.Height() && s.left == 0 && s.right == d.vt.Width()
}

func (d *display) streamLiveEnd(pos uv.Position, hidden bool) int {
	h := d.vt.Height()
	if h <= 0 {
		return 0
	}
	last := d.lastNonEmptyRow()
	liveEnd := 0
	if last >= 0 {
		liveEnd = last + 1
	}
	if !hidden && pos.Y+1 > liveEnd {
		liveEnd = pos.Y + 1
	}
	return min(liveEnd, h)
}

func (d *display) activeHistory() *history {
	if d.vt.IsAltScreen() {
		return &d.alt
	}
	return &d.main
}

func (d *display) setupHistory() {
	// Intercept raw OSC 8 before cvt's default handler so untrusted 0x7f bytes
	// cannot spoof our internal semicolon sentinel and multi-semicolon URIs are
	// applied only after validation via d.setLink.
	d.vt.RegisterOscHandler(8, func(data []byte) bool {
		if d.internalLink {
			return false
		}
		if bytes.IndexByte(data, 0x7f) >= 0 || bytes.Count(data, []byte{';'}) != 2 {
			return true
		}
		return false
	})
	d.vt.Scrollback().SetSink(func(line uv.Line) {
		if d.erasing {
			return
		}
		d.main.push(makeHistoryLine(line, d.wrap.popScrolledMain()))
		if d.top == 0 && d.bottom == d.wrap.rows {
			d.main.scrolled = true
		} else {
			d.main.markClear()
		}
	})
	// cvt intentionally has no alternate-screen scrollback. Capture rows
	// *before* scrolling or erasing, not a sample at each PTY read boundary.
	d.vt.RegisterCsiHandler('r', func(params ansi.Params) bool {
		top, _, _ := params.Param(0, 1)
		bottom, _, _ := params.Param(1, d.vt.Height())
		if bottom == 0 {
			bottom = d.vt.Height()
		}
		if top >= 1 && top < bottom && bottom <= d.vt.Height() {
			d.top, d.bottom = top-1, bottom
		}
		return false
	})
	for _, cmd := range []int{'S', 'M', 'J'} {
		d.vt.RegisterCsiHandler(cmd, func(params ansi.Params) bool {
			n, _, _ := params.Param(0, 0)
			if cmd == 'J' && n == 3 {
				*d.activeHistory() = history{}
				if !d.vt.IsAltScreen() {
					d.streamEpoch++
					for _, v := range d.viewers {
						v.nativeEnd = 0
						v.nativePushed = 0
						if v.origin.Y < 0 {
							v.resync = true
						}
					}
				}
				return true // ED 3 clears saved lines, not the visible grid
			}
			if cmd == 'J' {
				// Full-screen redraws (including repeated OMP repaints)
				// are not scroll events. cvt normally saves every row.
				d.erasing = n == 2
				return false
			}
			if d.vt.IsAltScreen() {
				if cmd == 'S' || d.vt.CursorPosition().Y == d.top {
					for i := range min(max(1, n), d.bottom-d.top) {
						d.alt.push(d.rowWithWrap(d.top+i, d.wrap.popScrolledAlt()))
					}
				}
			}
			return false
		})
	}
}

func (d *display) applyWrapBreaks() {
	if d.wrap.breakMainBefore {
		d.main.breakWrap()
		d.wrap.breakMainBefore = false
	}
	if d.wrap.breakAltBefore {
		d.alt.breakWrap()
		d.wrap.breakAltBefore = false
	}
}

func (d *display) applyPostWrite() {
	if d.wrap.clearedMain {
		d.main.markClear()
		d.streamEpoch++
		d.wrap.clearedMain = false
	}
}

func (d *display) syncWrapAfterResize(keepHistory bool) {
	d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
	d.applyWrapBreaks()
	if !keepHistory {
		d.main.markClear()
	}
	d.streamEpoch++
	d.wrap.reconcile(d.vt.CursorPosition(), d.vt.IsAltScreen())
}

func (d *display) applyPendingLink() {
	if d.setLink != nil {
		l := *d.setLink
		d.setLink = nil
		d.resetLink = false
		enc := strings.ReplaceAll(l.URL, ";", "\x7f")
		d.internalLink = true
		_, _ = d.vt.Write([]byte("\x1b]8;" + l.Params + ";" + enc + "\x1b\\"))
		d.internalLink = false
		return
	}
	if d.resetLink {
		d.resetLink = false
		_, _ = d.vt.Write([]byte(osc8Reset))
	}
}

func (d *display) gridAtBoundary() bool {
	return d.boundary.State() == parser.GroundState || len(d.gridPrefix) != 0
}

type savedMainGrid struct {
	cols       int
	lines      []historyLine
	wrap       wrapScreen
	last       int
	hidden     bool
	anchored   bool
	resized    bool
	leftAnchor bool
}

func (d *display) saveMainGrid() {
	s := &savedMainGrid{
		cols:     d.vt.Width(),
		lines:    make([]historyLine, d.vt.Height()),
		wrap:     d.wrap.scrs[0],
		last:     d.lastNonEmptyRow(),
		hidden:   d.vt.CursorHidden(),
		anchored: d.bottomAnchored(d.vt.CursorPosition(), d.vt.CursorHidden()),
	}
	if s.wrap.promptRows > 0 && s.wrap.redrawY == s.wrap.y && !s.hidden && d.positionedMain() {
		s.last = max(s.last, s.wrap.promptRows-1)
	}
	for y := range s.lines {
		s.lines[y] = d.rowWithWrap(y, s.wrap.rows[y])
	}
	d.savedMain = s
}

func (d *display) writeSavedMain(b *bytes.Buffer, v *viewer) {
	s := d.savedMain
	if s == nil {
		return
	}
	cols, rows := int(v.cols), int(v.rows)
	top := gridCropTop(rows, s.wrap.y, s.last, s.hidden)
	if !v.seedMain && s.wrap.bottomPrompt && v.origin.Y < 0 && rows > len(s.lines) {
		top = len(s.lines) - rows
	} else if s.anchored && rows > len(s.lines) {
		top = -min(d.main.liveRows(), rows-len(s.lines))
	}
	x, y := min(s.wrap.x, cols-1), max(0, min(rows-1, s.wrap.y-top))
	if v.seedMain {
		window := make([]historyLine, 0, rows)
		for y := top; y < 0; y++ {
			line, _ := d.main.atSeq(d.main.pushed - uint64(-y))
			window = append(window, line)
		}
		window = append(window, s.lines[max(0, top):min(len(s.lines), top+rows)]...)
		b.WriteString("\x1b[0m")
		writeHistoryRows(b, window, cols, rows, 0)
	} else {
		start := b.Len()
		d.writeGridRows(b, v, uv.Pos(0, top), false, true, s)
		visible := min(rows, len(s.lines)-top)
		if visible < len(v.lines) {
			b.WriteString(ansi.CursorPosition(1, visible+1) + "\x1b[0m\x1b[J")
		}
		if b.Len() == start && v.cursor.X == x && v.cursor.Y-v.origin.Y == y && v.hidden == s.hidden {
			return
		}
	}
	b.WriteString(ansi.CursorPosition(x+1, y+1))
	if s.hidden && (v.seedMain || !v.hidden) {
		b.WriteString("\x1b[?25l")
	} else if !s.hidden && v.hidden {
		b.WriteString("\x1b[?25h")
	}
}

func (d *display) restoreMainGrid() {
	s := d.savedMain
	d.savedMain = nil
	if s == nil || !s.resized {
		return
	}
	cols, rows := d.vt.Width(), d.vt.Height()
	d.vt.Resize(s.cols, len(s.lines))
	d.wrap.sync(s.cols, len(s.lines), false)
	d.wrap.scrs[0] = s.wrap
	for y, line := range s.lines {
		d.setGridRow(y, line.cells)
	}
	d.resizeGrid(cols, rows, s.leftAnchor, s)
}

// Stop at a synchronized frame boundary even if the same PTY read
// contains the beginning of another redraw.
func (d *display) writeGrid(data []byte) int {
	d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
	d.applyWrapBreaks()
	d.boundaryAlt = d.vt.IsAltScreen()
	prefixAt := -1
	if len(d.gridPrefix) > 0 {
		prefixAt = 0
	}
	flush := func(chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		if len(d.gridPrefix) > 0 {
			d.wrap.write(d.gridPrefix)
			_, _ = d.vt.Write(d.gridPrefix)
			d.gridPrefix = d.gridPrefix[:0]
		}
		d.wrap.write(chunk)
		d.applyWrapBreaks()
		_, _ = d.vt.Write(chunk)
		d.wrap.reconcile(d.vt.CursorPosition(), d.vt.IsAltScreen())
		d.applyPostWrite()
	}
	start := 0
	for i := 0; i < len(data); {
		if d.boundary.State() == parser.GroundState && !d.resetLink && d.setLink == nil {
			b := data[i]
			if b >= 0x20 && b < 0x7f || !d.boundaryAlt && (b == '\n' || b == '\r' || b == '\t') {
				i++
				for i < len(data) {
					c := data[i]
					if c >= 0x20 && c < 0x7f || !d.boundaryAlt && (c == '\n' || c == '\r' || c == '\t') {
						i++
						continue
					}
					break
				}
				continue
			}
			if b >= 0xc2 && b <= 0xf4 {
				if r, n := utf8.DecodeRune(data[i:]); n > 1 && r != utf8.RuneError {
					i += n
					continue
				}
			}
		}
		b := data[i]
		syncing := d.syncing
		wasAlt := d.boundaryAlt
		d.decstr = false
		d.edSeen = false
		d.risSeen = false
		if b < 0x20 || b == ansi.CSI {
			prefixAt = -1
			if (b == ansi.ESC || b == ansi.CSI) && d.boundary.State() == parser.GroundState {
				prefixAt = i
			}
		}
		d.boundary.Advance(b)
		if d.risSeen {
			d.savedMain = nil
		} else if wasAlt != d.boundaryAlt {
			if d.boundaryAlt {
				flush(data[start:i])
				d.saveMainGrid()
				start = i
			}
			flush(data[start : i+1])
			start = i + 1
			if !d.boundaryAlt {
				d.restoreMainGrid()
			}
		}
		if d.decstr {
			d.decstr = false
			d.resetLink = false
			d.setLink = nil
			d.edSeen = false
			flush(data[start : i+1])
			d.erasing = false
			// cvt does not implement DECSTR (CSI ! p); clear DECCKM, scroll
			// margins, and any active OSC 8 span locally without moving cursor.
			_, _ = d.vt.Write([]byte("\x1b[?1l" + osc8Reset))
			d.top, d.bottom = 0, d.vt.Height()
			start = i + 1
			i++
			continue
		}
		if syncing && !d.syncing {
			ed := d.edSeen
			d.edSeen = false
			flush(data[start : i+1])
			if ed {
				d.erasing = false
			}
			d.applyPendingLink()
			return i + 1
		}
		if (d.resetLink || d.setLink != nil) && d.boundary.State() == parser.GroundState {
			ed := d.edSeen
			d.edSeen = false
			flush(data[start : i+1])
			if ed {
				d.erasing = false
			}
			// Apply validated multi-semicolon OSC 8 links or close invalid/unsafe
			// links cleanly in cvt.
			d.applyPendingLink()
			start = i + 1
			i++
			continue
		}
		if d.edSeen || d.risSeen {
			d.edSeen = false
			d.risSeen = false
			flush(data[start : i+1])
			d.erasing = false
			start = i + 1
			i++
			continue
		}
		if d.boundaryAlt && (b == '\n' || b == '\v' || b == '\f') {
			if st := d.boundary.State(); st != parser.OscStringState && st != parser.DcsStringState && st != parser.SosStringState && st != parser.PmStringState && st != parser.ApcStringState {
				if start < i {
					flush(data[start:i])
				}
				if d.vt.IsAltScreen() && d.vt.CursorPosition().Y == d.bottom-1 {
					d.alt.push(d.row(d.top))
				}
				start = i
			}
		}
		i++
	}
	if start < len(data) {
		if prefixAt >= start && len(d.gridPrefix)+len(data)-prefixAt <= maxEscBuf {
			switch d.boundary.State() {
			case parser.EscapeState, parser.CsiEntryState, parser.CsiParamState, parser.CsiIntermediateState:
				flush(data[start:prefixAt])
				d.gridPrefix = append(d.gridPrefix, data[prefixAt:]...)
				return len(data)
			}
		}
		flush(data[start:])
	}
	return len(data)
}

func nextCellIndex(line uv.Line, i int) int {
	j := i + 1
	for j < len(line) && line[j].Width == 0 {
		j++
	}
	return j
}

// wrapLogicalLine wraps one logical line at cell/grapheme boundaries without
// ever splitting wide glyphs or combining clusters.
func wrapLogicalLine(dst []historyLine, line uv.Line, cols int) []historyLine {
	if cols <= 0 {
		return dst
	}
	if len(line) == 0 {
		return append(dst, historyLine{})
	}
	start := 0
	rowIdx := 0
	for start < len(line) {
		for start < len(line) && line[start].Width <= 0 {
			start++
		}
		if start >= len(line) {
			if rowIdx == 0 {
				dst = append(dst, historyLine{})
			}
			break
		}
		i := start
		col := 0
		for i < len(line) {
			c := line[i]
			if c.Width <= 0 {
				i++
				continue
			}
			w := c.Width
			if col > 0 && col+w > cols {
				break
			}
			nxt := nextCellIndex(line, i)
			if col == 0 && w > cols {
				i = nxt
				break
			}
			col += w
			i = nxt
		}
		dst = append(dst, historyLine{cells: line[start:i], wrapped: i < len(line)})
		start = i
		rowIdx++
	}
	return dst
}

type streamRowID struct {
	epoch   uint64
	lineKey uint64
	subRow  int
}

type streamVisualRow struct {
	id      streamRowID
	cells   uv.Line
	width   int
	wrapped bool
}

func canStreamRowContinue(prev, next *streamVisualRow, cols int) bool {
	if !prev.wrapped || len(next.cells) == 0 || cols <= 0 {
		return false
	}
	first := next.cells[0]
	if first.Width <= 0 || first.Width > cols {
		return false
	}
	if prev.width == cols {
		return true
	}
	return prev.width < cols && first.Width > 1 && prev.width+first.Width > cols
}

// streamRing holds at most limit trailing wrapped visual rows, reusing slot
// and cell slices across paints to keep memory strictly bounded even on
// long unbroken streams or 1-column viewers.
type streamRing struct {
	slots []streamVisualRow
	head  int
	count int
	limit int
	total int
}

func (r *streamRing) reset(limit int) {
	if limit < 1 {
		limit = 1
	}
	r.limit = limit
	r.head = 0
	r.count = 0
	r.total = 0
	if cap(r.slots) > limit*2 && cap(r.slots) > 512 {
		r.slots = nil
	} else if len(r.slots) > limit {
		r.slots = r.slots[:limit]
	}
}

func (r *streamRing) release() {
	r.slots = nil
	r.head, r.count, r.limit, r.total = 0, 0, 0, 0
}

func (r *streamRing) baseTotal() int {
	return r.total - r.count
}

func (r *streamRing) at(i int) *streamVisualRow {
	return &r.slots[(r.head+i)%len(r.slots)]
}

func (r *streamRing) allocSlot(maxCellCap int) *streamVisualRow {
	var slot *streamVisualRow
	if r.count < r.limit {
		if r.head == 0 {
			if r.count < len(r.slots) {
				slot = &r.slots[r.count]
			} else {
				r.slots = append(r.slots, streamVisualRow{})
				slot = &r.slots[r.count]
			}
		} else {
			slot = &r.slots[(r.head+r.count)%len(r.slots)]
		}
		r.count++
	} else {
		slot = &r.slots[r.head]
		r.head = (r.head + 1) % len(r.slots)
	}
	r.total++
	if cap(slot.cells) > maxCellCap {
		slot.cells = nil
	} else {
		slot.cells = slot.cells[:0]
	}
	slot.width = 0
	slot.wrapped = false
	return slot
}

// pushWrappedLogical streams cells across raw rows seq0..seq1 into the bounded
// ring at width cols without allocating a joined uv.Line or unbounded chunks.
func (r *streamRing) pushWrappedLogical(
	epoch, lineKey uint64,
	seq0, seq1 uint64,
	cols int,
	rowLen func(uint64) int,
	cellAt func(uint64, int) uv.Cell,
	hasCursor bool, cursorSeq uint64, cursorOffX int,
) (curAbs int, curX int, curFound bool) {
	maxCellCap := max(cols*2+4, 16)
	subRow := 0
	col := 0
	slot := r.allocSlot(maxCellCap)
	slot.id = streamRowID{epoch: epoch, lineKey: lineKey, subRow: 0}

	for seq := seq0; seq <= seq1; seq++ {
		n := rowLen(seq)
		inCurRow := hasCursor && seq == cursorSeq
		for x := 0; x < n; {
			c := cellAt(seq, x)
			if c.Width <= 0 {
				x++
				continue
			}
			w := c.Width
			nxt := x + 1
			if w > 1 {
				for nxt < n && cellAt(seq, nxt).Width == 0 {
					nxt++
				}
			}
			if col > 0 && col+w > cols {
				slot.width = col
				slot.wrapped = true
				subRow++
				slot = r.allocSlot(maxCellCap)
				slot.id = streamRowID{epoch: epoch, lineKey: lineKey, subRow: subRow}
				col = 0
			}
			if inCurRow && !curFound && cursorOffX >= x && cursorOffX < nxt {
				curAbs = r.total - 1
				curX = min(col, cols-1)
				curFound = true
			}
			slot.cells = append(slot.cells, c)
			for range w - 1 {
				slot.cells = append(slot.cells, uv.Cell{})
			}
			col += w
			x = nxt
		}
		if inCurRow && !curFound && cursorOffX >= n && seq == seq1 {
			curAbs = r.total - 1
			if col < cols {
				curX = col
			} else {
				curX = cols - 1
			}
			curFound = true
		}
	}
	slot.width = col
	slot.wrapped = false
	if hasCursor && !curFound {
		curAbs = r.total - 1
		if col < cols {
			curX = col
		} else {
			curX = cols - 1
		}
		curFound = true
	}
	return curAbs, curX, curFound
}

// buildStreamVisuals extracts a strictly bounded tail of the current un-cleared
// main stream directly into ring at width cols without copying live rows or
// allocating joined logical lines.
func (d *display) buildStreamVisuals(ring *streamRing, cols, rows, maxRows int, wantKey uint64, haveWant bool, pos uv.Position, hidden bool) (curIdx, curX int, hasCur bool) {
	if cols <= 0 || maxRows <= 0 {
		ring.reset(1)
		return 0, 0, false
	}
	ring.reset(maxRows)
	liveEnd := d.streamLiveEnd(pos, hidden)
	streamStart := max(d.main.base(), d.main.clearSeq)
	totalEnd := d.main.pushed + uint64(liveEnd)
	if totalEnd <= streamStart {
		return 0, 0, !hidden
	}

	vtWidth := d.vt.Width()
	cursorSeq := d.main.pushed + uint64(pos.Y)
	cursorActive := !hidden && pos.Y >= 0 && pos.Y < liveEnd
	cursorOffX := pos.X
	if d.wrap.atPhantom {
		cursorOffX = vtWidth
	}

	rawMeta := func(seq uint64) (length int, wrapped bool) {
		if seq < d.main.pushed {
			line, ok := d.main.atSeq(seq)
			if !ok {
				return 0, false
			}
			return len(line.cells), line.wrapped
		}
		y := int(seq - d.main.pushed)
		rw := d.wrap.rowAt(y)
		if y == liveEnd-1 {
			rw.wrapped = false
			rw.wrapCols = 0
		}
		minEnd := 0
		if cursorActive && y == pos.Y {
			minEnd = cursorOffX
		}
		return d.vtRowEnd(y, rw, minEnd), rw.wrapped && int(rw.wrapCols) > 0 && int(rw.wrapCols) <= vtWidth
	}
	rowLen := func(seq uint64) int {
		n, _ := rawMeta(seq)
		return n
	}
	cellAt := func(seq uint64, x int) uv.Cell {
		if seq < d.main.pushed {
			line, _ := d.main.atSeq(seq)
			return line.cells[x]
		}
		y := int(seq - d.main.pushed)
		c := *d.vt.CellAt(x, y)
		c.Link = d.cellLink(c.Link)
		return c
	}

	cellBudget := maxRows * max(cols, 2)
	var scanFrom uint64
	anchored := false
	if haveWant && wantKey >= streamStart && wantKey < totalEnd && totalEnd-wantKey <= uint64(maxRows+64) {
		wantBudget := cellBudget + vtWidth
		cells := 0
		within := true
		for seq := wantKey; seq < totalEnd; seq++ {
			n, _ := rawMeta(seq)
			cells += n
			if cells > wantBudget {
				within = false
				break
			}
		}
		if within {
			scanFrom = wantKey
			anchored = true
		}
	}
	if !anchored {
		// If a previous anchor aged past maxRows+cellBudget, paintStreamBody
		// falls back to an in-place repaint of only the visible rows, so cap
		// the backwards scan and ring to rows instead of rows+maxNativeScroll.
		targetRows := maxRows
		if haveWant && rows > 0 && rows < targetRows {
			targetRows = rows
			ring.reset(targetRows)
		}
		targetCells := targetRows * max(cols, 2)
		scanFrom = totalEnd
		collectedRows := 0
		collectedCells := 0
		lineCells := 0
		for scanFrom > streamStart {
			seq := scanFrom - 1
			n, _ := rawMeta(seq)
			collectedCells += n
			lineCells += n
			scanFrom = seq
			if collectedCells >= targetCells {
				break
			}
			prevWrapped := false
			if seq > streamStart {
				_, prevWrapped = rawMeta(seq - 1)
			}
			if !prevWrapped {
				if lineCells == 0 {
					collectedRows++
				} else {
					collectedRows += (lineCells + cols - 1) / cols
				}
				lineCells = 0
				if collectedRows >= targetRows {
					break
				}
			}
		}
	}

	curAbs := 0
	for seq := scanFrom; seq < totalEnd; {
		lineKey := seq
		endSeq := seq
		for endSeq+1 < totalEnd {
			_, wrapped := rawMeta(endSeq)
			if !wrapped {
				break
			}
			endSeq++
		}
		inLine := cursorActive && cursorSeq >= lineKey && cursorSeq <= endSeq
		abs, x, found := ring.pushWrappedLogical(d.streamEpoch, lineKey, seq, endSeq, cols, rowLen, cellAt, inLine, cursorSeq, cursorOffX)
		if found {
			curAbs, curX, hasCur = abs, x, true
		}
		seq = endSeq + 1
	}
	if hasCur {
		base := ring.baseTotal()
		if curAbs >= base && curAbs < ring.total {
			curIdx = curAbs - base
		} else {
			hasCur = false
		}
	}
	return curIdx, curX, hasCur
}

// reflowMainGrid losslessly reflows normal main-screen streamed text across a
// PTY width change (e.g. focus handoff between wide and narrow terminals)
// without cropping readable text, splitting graphemes, losing styles/links, or
// amplifying memory beyond historyLimit+newRows wrapped rows.
func (d *display) reflowMainGrid(newCols, newRows int) {
	oldCols, oldRows := d.vt.Width(), d.vt.Height()
	pos := d.vt.CursorPosition()
	hidden := d.vt.CursorHidden()
	liveEnd := d.streamLiveEnd(pos, hidden)

	if liveEnd == 0 && d.main.pushed <= d.main.clearSeq {
		d.vt.Resize(newCols, newRows)
		d.wrap.cols, d.wrap.rows = newCols, newRows
		d.wrap.scrs[0] = newWrapScreen(newCols, newRows)
		d.wrap.scrs[1] = newWrapScreen(newCols, newRows)
		d.wrap.scrs[1].positioned = true
		d.wrap.tabstops = uv.DefaultTabStops(newCols)
		d.wrap.atPhantom = false
		d.wrap.resetGrapheme()
		d.wrap.resetScrolled()
		d.top, d.bottom = 0, newRows
		d.streamEpoch++
		return
	}

	keepCap := historyLimit + newRows
	maxKeepCells := keepCap * max(newCols, 2)
	maxPopCells := min(maxKeepCells, max(newRows*max(newCols, 2)*2, oldCols*newRows))

	cursorActive := !hidden && pos.Y >= 0 && pos.Y < liveEnd
	cursorOffX := pos.X
	if d.wrap.atPhantom {
		cursorOffX = oldCols
	}

	// Skip unreachable leading live rows when shrinking onto a tiny width
	// (e.g. 512x100 -> 1x24) where older rows would immediately evict from d.main.
	liveStart := 0
	liveCells := 0
	for y := liveEnd - 1; y >= 0; y-- {
		rw := d.wrap.rowAt(y)
		if y == liveEnd-1 {
			rw.wrapped = false
			rw.wrapCols = 0
		}
		minEnd := 0
		if cursorActive && y == pos.Y {
			minEnd = cursorOffX
		}
		liveCells += d.vtRowEnd(y, rw, minEnd)
		liveStart = y
		if liveCells >= maxKeepCells && (!cursorActive || y <= pos.Y) {
			break
		}
	}

	liveRaw := make([]historyLine, 0, liveEnd-liveStart)
	for y := liveStart; y < liveEnd; y++ {
		rw := d.wrap.rowAt(y)
		if y == liveEnd-1 {
			rw.wrapped = false
			rw.wrapCols = 0
		}
		minEnd := 0
		if cursorActive && y == pos.Y {
			minEnd = cursorOffX
		}
		liveRaw = append(liveRaw, d.rowWithWrapMin(y, rw, minEnd))
	}

	// Pull bounded un-cleared stream rows from d.main only when live rows do
	// not already fill the keep budget.
	var poppedRev []historyLine
	poppedCells := 0
	popOne := func() bool {
		if len(poppedRev) >= historyLimit || poppedCells >= maxPopCells {
			return false
		}
		line, ok := d.main.popTail()
		if !ok {
			return false
		}
		poppedCells += len(line.cells)
		poppedRev = append(poppedRev, line)
		return true
	}
	if liveStart == 0 && liveCells < maxKeepCells {
		for {
			tail, ok := d.main.peekTail()
			if !ok || !tail.wrapped || d.main.pushed <= d.main.clearSeq {
				break
			}
			if !popOne() {
				break
			}
		}
		if newCols > oldCols || newRows > oldRows {
			extraLines := 0
			for extraLines < newRows && d.main.pushed > d.main.clearSeq && poppedCells < maxPopCells {
				if !popOne() {
					break
				}
				extraLines++
				for {
					tail, ok := d.main.peekTail()
					if !ok || !tail.wrapped || d.main.pushed <= d.main.clearSeq {
						break
					}
					if !popOne() {
						break
					}
				}
			}
		}
	}

	raw := make([]historyLine, 0, len(poppedRev)+len(liveRaw))
	for i := len(poppedRev) - 1; i >= 0; i-- {
		raw = append(raw, poppedRev[i])
	}
	raw = append(raw, liveRaw...)

	cursorRawIdx := len(poppedRev) + (pos.Y - liveStart)
	var ring streamRing
	ring.reset(keepCap)
	rowLen := func(seq uint64) int { return len(raw[seq].cells) }
	cellAt := func(seq uint64, x int) uv.Cell { return raw[seq].cells[x] }

	curAbs := 0
	curVisualX := 0
	hasCur := false
	for i := 0; i < len(raw); {
		j := i
		for raw[j].wrapped && j+1 < len(raw) {
			j++
		}
		inLine := cursorActive && cursorRawIdx >= i && cursorRawIdx <= j
		abs, x, found := ring.pushWrappedLogical(0, uint64(i), uint64(i), uint64(j), newCols, rowLen, cellAt, inLine, uint64(cursorRawIdx), cursorOffX)
		if found {
			curAbs, curVisualX, hasCur = abs, x, true
		}
		i = j + 1
	}

	curVisualRow := 0
	if hasCur {
		base := ring.baseTotal()
		if curAbs >= base && curAbs < ring.total {
			curVisualRow = curAbs - base
		} else {
			hasCur = false
		}
	}

	overflow := 0
	visEnd := ring.count
	if ring.count > newRows {
		if hasCur && curVisualRow < visEnd-newRows {
			visEnd = min(ring.count, max(curVisualRow+1, newRows))
		}
		overflow = visEnd - newRows
		for i := range overflow {
			slot := ring.at(i)
			d.main.push(historyLine{cells: slot.cells, wrapped: slot.wrapped})
		}
	}
	visCount := visEnd - overflow

	d.vt.Resize(newCols, newRows)
	for y := range newRows {
		x := 0
		if y < visCount {
			cells := ring.at(overflow + y).cells
			for i := 0; i < len(cells); {
				c := cells[i]
				if c.Width <= 0 {
					i++
					continue
				}
				if x+c.Width > newCols {
					break
				}
				d.vt.SetCell(x, y, &c)
				x += c.Width
				i = nextCellIndex(cells, i)
			}
		}
		for ; x < newCols; x++ {
			blank := uv.EmptyCell
			d.vt.SetCell(x, y, &blank)
		}
	}

	newX, newY := 0, 0
	if hasCur {
		newX = max(0, min(curVisualX, newCols-1))
		newY = max(0, min(curVisualRow-overflow, newRows-1))
	} else if visCount > 0 {
		newY = visCount - 1
	}
	if cur := d.vt.CursorPosition(); cur.X != newX || cur.Y != newY {
		_, _ = d.vt.WriteString(ansi.CursorPosition(newX+1, newY+1))
	}

	d.wrap.cols, d.wrap.rows = newCols, newRows
	d.wrap.scrs[0] = newWrapScreen(newCols, newRows)
	d.wrap.scrs[0].hasContent = visCount > 0
	d.wrap.scrs[0].positioned = false
	d.wrap.scrs[0].x, d.wrap.scrs[0].y = newX, newY
	if visCount > 0 {
		d.wrap.scrs[0].maxY = visCount - 1
	}
	for y := range visCount {
		slot := ring.at(overflow + y)
		if slot.wrapped && y+1 < visCount {
			d.wrap.scrs[0].rows[y] = rowWrap{
				wrapped:  true,
				wrapCols: uint16(min(newCols, slot.width)),
			}
		}
	}
	d.wrap.scrs[1] = newWrapScreen(newCols, newRows)
	d.wrap.scrs[1].positioned = true
	d.wrap.tabstops = uv.DefaultTabStops(newCols)
	d.wrap.atPhantom = false
	d.wrap.resetGrapheme()
	d.wrap.resetScrolled()
	d.wrap.breakMainBefore = false
	d.wrap.breakAltBefore = true
	d.top, d.bottom = 0, newRows
	d.streamEpoch++
}

type scrollView struct {
	source       []uv.Line
	fixed        []rowWrap
	preLiveCount int
	vtRows       int
	wrapped      []historyLine
	cols, rows   int
	offset       int
}

func (d *display) snapshot() *scrollView {
	d.wrap.sync(d.vt.Width(), d.vt.Height(), d.vt.IsAltScreen())
	d.applyWrapBreaks()
	isAlt := d.vt.IsAltScreen()
	h := d.activeHistory()
	liveEnd := d.streamLiveEnd(d.vt.CursorPosition(), d.vt.CursorHidden())
	histCount := h.count
	preStreamRaw := histCount
	if !isAlt && d.canReflowStream() {
		if d.main.clearSeq > d.main.base() {
			preStreamRaw = min(histCount, int(d.main.clearSeq-d.main.base()))
		} else {
			preStreamRaw = 0
		}
	}
	raw := make([]historyLine, 0, histCount+liveEnd)
	raw = h.appendAll(raw)
	for y := range liveEnd {
		rw := d.wrap.rowAt(y)
		if y == liveEnd-1 {
			rw.wrapped = false
			rw.wrapCols = 0
		}
		if isAlt {
			rw.positioned = true
		}
		raw = append(raw, d.rowWithWrap(y, rw))
	}
	// Join only consecutive rows backed by explicit DECAWM soft-wrap metadata
	// on non-positioned main-screen rows; hard lines, alternate screens, and
	// cursor-positioned TUI rows always remain separate.
	logical := make([]uv.Line, 0, len(raw))
	fixed := make([]rowWrap, 0, len(raw))
	preLiveCount := 0
	for i := 0; i < len(raw); {
		if isAlt || raw[i].positioned || !raw[i].wrapped || i+1 >= len(raw) || raw[i+1].positioned {
			logical = append(logical, raw[i].cells)
			// A positioned row cannot reflow, but the original terminal may
			// have wrapped a continuous link across it at this exact width.
			fixed = append(fixed, rowWrap{
				positioned: isAlt || raw[i].positioned,
				wrapped:    raw[i].wrapped,
				wrapCols:   uint16(d.vt.Width()),
			})
			if i < preStreamRaw {
				preLiveCount++
			}
			i++
			continue
		}
		j := i
		size := len(raw[j].cells)
		for raw[j].wrapped && j+1 < len(raw) && !raw[j+1].positioned {
			j++
			size += len(raw[j].cells)
		}
		joined := make(uv.Line, 0, size)
		for k := i; k <= j; k++ {
			joined = append(joined, raw[k].cells...)
		}
		logical = append(logical, joined)
		fixed = append(fixed, rowWrap{})
		if j < preStreamRaw {
			preLiveCount++
		}
		i = j + 1
	}
	return &scrollView{source: logical, fixed: fixed, preLiveCount: preLiveCount, vtRows: d.vt.Height()}
}

// Never split a double-width cell across two rows. The original logical lines
// are retained so a resize can wrap them again without losing the right edge.
// Cursor-positioned TUI and alternate-screen lines are never reflowed.
func (s *scrollView) wrap(cols, rows int) {
	if s.cols == cols && s.rows == rows || cols <= 0 || rows <= 0 {
		return
	}
	s.cols, s.rows, s.wrapped = cols, rows, s.wrapped[:0]
	maxRows := max(maxScrollWrapped, rows*4)
	maxLineCells := maxRows * max(cols, 2)
	preWrapped := 0
	for idx, line := range s.source {
		if idx < len(s.fixed) && s.fixed[idx].positioned {
			rw := s.fixed[idx]
			s.wrapped = append(s.wrapped, historyLine{cells: line, wrapped: rw.wrapped && int(rw.wrapCols) == cols})
		} else {
			if len(line) > maxLineCells {
				cut := len(line) - maxLineCells
				for cut < len(line) && line[cut].Width == 0 {
					cut++
				}
				line = line[cut:]
			}
			s.wrapped = wrapLogicalLine(s.wrapped, line, cols)
		}
		if len(s.wrapped) > maxRows {
			drop := len(s.wrapped) - maxRows
			copy(s.wrapped, s.wrapped[drop:])
			s.wrapped = s.wrapped[:maxRows]
			preWrapped = max(0, preWrapped-drop)
		}
		if idx+1 == s.preLiveCount {
			preWrapped = len(s.wrapped)
		}
	}
	liveWrapped := len(s.wrapped) - preWrapped
	padTarget := min(rows, s.vtRows)
	if preWrapped > 0 && len(s.wrapped) > rows && liveWrapped < padTarget {
		for range padTarget - liveWrapped {
			s.wrapped = append(s.wrapped, historyLine{})
		}
	}
}

func writeLink(b *bytes.Buffer, cur *uv.Link, next uv.Link) {
	if *cur == next {
		return
	}
	if !cur.IsZero() {
		b.WriteString(osc8Reset)
		*cur = uv.Link{}
	}
	if !next.IsZero() {
		b.WriteString("\x1b]8;")
		b.WriteString(next.Params)
		b.WriteByte(';')
		b.WriteString(next.URL)
		b.WriteString("\x1b\\")
		*cur = next
	}
}

func writeCell(b *bytes.Buffer, style *uv.Style, link *uv.Link, c *uv.Cell) {
	// Stream and history cells already carry decoded, validated links.
	writeCellLink(b, style, link, c, c.Link)
}

func writeCellLink(b *bytes.Buffer, style *uv.Style, link *uv.Link, c *uv.Cell, cLink uv.Link) {
	if !c.Style.Equal(style) {
		b.WriteString(c.Style.Diff(style))
		*style = c.Style
	}
	writeLink(b, link, cLink)
	if len(c.Content) > 0 && len(c.Content) <= 128 && utf8.ValidString(c.Content) && strings.IndexFunc(c.Content, unicode.IsControl) < 0 {
		b.WriteString(c.Content)
	} else {
		b.WriteRune(unicode.ReplacementChar)
	}
}

const (
	mouseReset = "\x1b[?9l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1005l\x1b[?1006l\x1b[?1015l"
	wheelMode  = "\x1b[?1000h\x1b[?1006h"
)

func (d *display) scroll(v *viewer, lines int) {
	d.Lock()
	defer d.Unlock()
	d.scrollLocked(v, lines)
}

func (d *display) scrollLocked(v *viewer, lines int) {
	if lines == 0 {
		if v.history == nil {
			return
		}
		v.history = nil
		d.refresh(v)
		return
	}
	was := v.history != nil
	prev := 0
	if was {
		prev = v.history.offset
	} else {
		if lines < 0 {
			return
		}
		v.history = d.snapshot()
	}
	v.scrollBy(lines)
	if v.history != nil {
		v.caps.paste5522.drop()
	}
	if !was && v.history == nil || was && v.history != nil && v.history.offset == prev {
		return
	}
	d.refresh(v)
}

// Reflow on resize too: once the snapshot fits, offset zero means live.
// Keeping a snapshot there would hide new output behind a frozen last row.
func (v *viewer) scrollBy(lines int) {
	s := v.history
	s.wrap(int(v.cols), int(v.rows))
	s.offset = min(len(s.wrapped)-int(v.rows), s.offset+min(lines, len(s.wrapped)))
	if s.offset <= 0 {
		v.history = nil
	}
}

func canHistoryContinue(prev historyLine, prevEnd int, next historyLine, cols int) bool {
	if !prev.wrapped || len(next.cells) == 0 || cols <= 0 {
		return false
	}
	first := next.cells[0]
	if first.Width <= 0 || first.Width > cols {
		return false
	}
	if prevEnd == cols {
		return true
	}
	return prevEnd < cols && first.Width > 1 && prevEnd+first.Width > cols
}

func historyRowWidth(line uv.Line, cols int) int {
	at := 0
	for i := range line {
		c := &line[i]
		if at+c.Width > cols {
			break
		}
		at += c.Width
	}
	return at
}

func (v *viewer) paintHistory() {
	s := v.history
	end := len(s.wrapped) - s.offset
	window := s.wrapped[max(0, end-int(v.rows)):end]
	cols := int(v.cols)
	var b bytes.Buffer
	b.WriteString("\x18" + ansi.SetModeSynchronizedOutput + "\x1b[?6l\x1b[r\x1b[?7h\x1b[?25l\x1b[0m" + mouseReset)
	if v.linkOpen {
		b.WriteString(osc8Reset)
		v.linkOpen = false
	}
	if v.wheelCapture {
		b.WriteString(wheelMode)
		v.wheelActive = true
	} else {
		v.wheelActive = false
	}
	if v.viewport && !v.focusMode {
		b.WriteString(ansi.SetModeFocusEvent)
		v.focusMode = true
	}
	writeHistoryRows(&b, window, cols, int(v.rows), 0)
	b.WriteString("\x1b[0m" + ansi.ResetModeSynchronizedOutput)
	v.enqueue(b.Bytes())
}

// Native terminals only retain rows scrolled off the main screen. Paint the
// actual offscreen rows at the top and scroll exactly that many out with LF.
// Never replay application controls or scroll whatever was in the terminal.
func (v *viewer) writeNativeHistory(b *bytes.Buffer, count int, at func(int) historyLine) bool {
	if count == 0 {
		return false
	}
	start := b.Len()
	limit := start + 256<<10
	var window [maxNativeScroll]historyLine
	for i := 0; i < count; {
		n := min(count-i, int(v.rows))
		for j := range n {
			window[j] = at(i + j)
		}
		writeHistoryRows(b, window[:n], int(v.cols), n, limit)
		b.WriteString(ansi.CursorPosition(1, int(v.rows)))
		for range n {
			b.WriteString("\r\n")
		}
		if b.Len() > limit {
			// Never let a dense styled/link history displace the live frame.
			b.Truncate(start)
			return false
		}
		i += n
	}
	return true
}

func writeHistoryRows(b *bytes.Buffer, window []historyLine, cols, rows, limit int) {
	var style uv.Style
	var link uv.Link
	prevEnd := 0
	for y := range rows {
		continued := y > 0 && y < len(window) && canHistoryContinue(window[y-1], prevEnd, window[y], cols)
		if !continued {
			writeLink(b, &link, uv.Link{})
			if !style.IsZero() {
				b.WriteString("\x1b[0m")
				style = uv.Style{}
			}
			if y < len(window) {
				runEnd := y
				for runEnd+1 < len(window) && canHistoryContinue(window[runEnd], historyRowWidth(window[runEnd].cells, cols), window[runEnd+1], cols) {
					runEnd++
				}
				for cr := y + 1; cr <= runEnd; cr++ {
					b.WriteString(ansi.CursorPosition(1, cr+1))
					b.WriteString("\x1b[K")
				}
			}
			b.WriteString(ansi.CursorPosition(1, y+1))
			b.WriteString("\x1b[K")
			if y >= len(window) {
				prevEnd = 0
				continue
			}
		}
		line := window[y].cells
		at := 0
		for x := range line {
			c := &line[x]
			// A clipped wide cell consumes the rest of the source row;
			// no later glyph can occupy its first column.
			if at+c.Width > cols {
				break
			}
			if c.Width > 0 {
				writeCell(b, &style, &link, c)
				if limit != 0 && b.Len() > limit {
					return
				}
				at += c.Width
			}
		}
		nextContinues := y+1 < len(window) && canHistoryContinue(window[y], at, window[y+1], cols)
		if !nextContinues {
			writeLink(b, &link, uv.Link{})
			if !style.IsZero() {
				b.WriteString("\x1b[0m")
				style = uv.Style{}
			}
		}
		prevEnd = at
	}
	writeLink(b, &link, uv.Link{})
}
