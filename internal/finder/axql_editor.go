package finder

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
)

type axqlEditorMode uint8

const (
	axqlModeInsert axqlEditorMode = iota
	axqlModeNormal
	axqlModeVisual
)

const (
	axqlMaxVisibleSuggestions = 5
	// Readable slightly-muted gray for descriptions, Host scope, and shortcuts
	// on dark terminals (distinct from quieter ANSI 90 borders and normal fg).
	axqlMutedStyle  = "38;5;247"
	axqlBorderStyle = "90"
)

func clampByteCursor(s string, pos int) int {
	if pos < 0 {
		return 0
	}
	if pos > len(s) {
		pos = len(s)
	}
	for pos > 0 && pos < len(s) && !utf8.RuneStart(s[pos]) {
		pos--
	}
	return pos
}

func byteOffsetLineCol(s string, pos int) (line, col int) {
	pos = clampByteCursor(s, pos)
	line, col = 1, 1
	for _, r := range s[:pos] {
		if r == '\n' {
			line++
			col = 1
		} else {
			col++
		}
	}
	return line, col
}

type axqlLineSpan struct {
	start int
	end   int
	text  string
}

func splitAXQLLines(s string) []axqlLineSpan {
	var out []axqlLineSpan
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, axqlLineSpan{start: start, end: i, text: s[start:i]})
			start = i + 1
		}
	}
	out = append(out, axqlLineSpan{start: start, end: len(s), text: s[start:]})
	return out
}

type axqlEditor struct {
	text            string
	cursor          int // UTF-8 byte offset, always rune-boundary aligned
	preVisualCursor int // INSERT cursor before entering VISUAL without moving
	mode            axqlEditorMode
	visualAnchor    int  // UTF-8 byte offset where visual selection started
	visualActive    bool // true while in VISUAL mode
	visualLine      bool // true while extending linewise selection started by V
	visualSelected  bool // true only after intentional movement/range or line select in VISUAL
	scrollY         int
	scrollX         int
	inPaste         bool
	lastCR          bool
	comp            axql.CompletionResult
	compIdx         int
	compTop         int
	errSpan         *axql.Span
	hlText          string
	hlSpans         []axql.HighlightSpan
	hlRuns          int
}

func (e *axqlEditor) highlightSpans() []axql.HighlightSpan {
	if e.text == "" {
		e.hlText = ""
		e.hlSpans = nil
		return nil
	}
	if e.hlSpans != nil && e.hlText == e.text {
		return e.hlSpans
	}
	spans := axql.Highlight(e.text)
	if spans == nil {
		spans = []axql.HighlightSpan{}
	}
	e.hlSpans = spans
	e.hlText = e.text
	e.hlRuns++
	return e.hlSpans
}

func newAXQLEditor(initial string) axqlEditor {
	clean := sanitizeAXQLQueryText(initial)
	ed := axqlEditor{
		text:   clean,
		cursor: len(clean),
		mode:   axqlModeInsert,
	}
	ed.recomputeCompletions()
	return ed
}

func (e *axqlEditor) maxBytes() int {
	lim := axql.DefaultLimits().MaxQueryBytes
	if lim <= 0 {
		return 8192
	}
	return lim
}

func (e *axqlEditor) setText(s string) error {
	clean := sanitizeAXQLQueryText(s)
	if len(clean) > e.maxBytes() {
		return fmt.Errorf("query is %d bytes (limit %d bytes)", len(clean), e.maxBytes())
	}
	e.text = clean
	e.cursor = len(clean)
	e.mode = axqlModeInsert
	e.visualAnchor = 0
	e.visualActive = false
	e.visualLine = false
	e.visualSelected = false
	e.scrollY, e.scrollX = 0, 0
	e.errSpan = nil
	e.recomputeCompletions()
	return nil
}

func (e *axqlEditor) enterInsert() {
	e.mode = axqlModeInsert
	e.visualActive = false
	e.visualLine = false
	e.visualSelected = false
	e.cursor = clampByteCursor(e.text, e.cursor)
	e.recomputeCompletions()
}

func (e *axqlEditor) enterInsertAfter() {
	e.cursor = clampByteCursor(e.text, e.cursor)
	if e.cursor < len(e.text) && e.text[e.cursor] != '\n' {
		_, sz := utf8.DecodeRuneInString(e.text[e.cursor:])
		e.cursor += sz
	}
	e.enterInsert()
}

func clampVisualPos(s string, pos int) int {
	pos = clampByteCursor(s, pos)
	if len(s) == 0 {
		return 0
	}
	if pos == len(s) && s[pos-1] != '\n' {
		_, sz := utf8.DecodeLastRuneInString(s[:pos])
		return pos - sz
	}
	return pos
}

func clampVisualLinePos(s string, pos int) int {
	pos = clampVisualPos(s, pos)
	if len(s) > 0 && pos < len(s) && s[pos] == '\n' && pos > 0 && s[pos-1] != '\n' {
		_, sz := utf8.DecodeLastRuneInString(s[:pos])
		return pos - sz
	}
	return pos
}

func (e *axqlEditor) enterNormal() {
	if e.mode == axqlModeInsert {
		e.preVisualCursor = clampByteCursor(e.text, e.cursor)
		e.cursor = clampVisualLinePos(e.text, e.cursor)
	} else {
		e.cursor = clampVisualPos(e.text, e.cursor)
		e.preVisualCursor = e.cursor
	}
	e.mode = axqlModeNormal
	e.visualAnchor = e.cursor
	e.visualActive = false
	e.visualLine = false
	e.visualSelected = false
	e.recomputeCompletions()
}

func (e *axqlEditor) enterVisual() {
	if e.mode == axqlModeInsert {
		e.preVisualCursor = clampByteCursor(e.text, e.cursor)
		e.cursor = clampVisualLinePos(e.text, e.cursor)
	} else {
		e.cursor = clampVisualPos(e.text, e.cursor)
		e.preVisualCursor = e.cursor
	}
	e.mode = axqlModeVisual
	e.visualAnchor = e.cursor
	e.visualActive = true
	e.visualLine = false
	e.visualSelected = len(e.text) > 0
	e.recomputeCompletions()
}

func (e *axqlEditor) savedInsertCursor() int {
	if e.mode == axqlModeNormal {
		return clampByteCursor(e.text, e.preVisualCursor)
	}
	return clampByteCursor(e.text, e.cursor)
}

func (e *axqlEditor) clearVisualSelection() {
	e.enterNormal()
}

func (e *axqlEditor) reanchorVisual() {
	e.enterNormal()
}

func (e *axqlEditor) selectCurrentLine() {
	if len(e.text) == 0 {
		e.enterNormal()
		return
	}
	lines := splitAXQLLines(e.text)
	pos := clampByteCursor(e.text, e.cursor)
	for _, ln := range lines {
		if pos >= ln.start && pos <= ln.end {
			e.mode = axqlModeVisual
			e.visualAnchor = ln.start
			if len(ln.text) > 0 {
				_, sz := utf8.DecodeLastRuneInString(ln.text)
				e.cursor = ln.end - sz
			} else {
				e.cursor = ln.start
			}
			e.preVisualCursor = e.cursor
			e.visualActive = true
			e.visualLine = true
			e.visualSelected = len(ln.text) > 0
			e.recomputeCompletions()
			return
		}
	}
}

// hasIntentionalSelection reports whether the user actively selected a range
// or line in VISUAL mode (as opposed to merely pressing Esc from INSERT).
func (e *axqlEditor) hasIntentionalSelection() bool {
	if e.mode != axqlModeVisual || !e.visualActive || !e.visualSelected || len(e.text) == 0 {
		return false
	}
	lo, hi, ok := e.selectionRange()
	return ok && hi > lo
}

// selectedText returns the exact intentionally selected text in document order.
func (e *axqlEditor) selectedText() (string, bool) {
	if !e.hasIntentionalSelection() {
		return "", false
	}
	lo, hi, ok := e.selectionRange()
	if !ok || hi <= lo {
		return "", false
	}
	return e.text[lo:hi], true
}

// selectionRange returns the inclusive [start, end) byte range of the active
// VISUAL selection in document order (even when reverse-selected).
func (e *axqlEditor) selectionRange() (start, end int, ok bool) {
	if e.mode != axqlModeVisual || !e.visualActive || len(e.text) == 0 {
		return 0, 0, false
	}
	a := clampByteCursor(e.text, e.visualAnchor)
	c := clampByteCursor(e.text, e.cursor)
	if e.visualLine {
		lines := splitAXQLLines(e.text)
		lineOf := func(pos int) int {
			for i, ln := range lines {
				if pos >= ln.start && pos <= ln.end {
					return i
				}
			}
			return len(lines) - 1
		}
		first := min(lineOf(a), lineOf(c))
		last := max(lineOf(a), lineOf(c))
		lo, hi := lines[first].start, lines[last].end
		if hi <= lo {
			return 0, 0, false
		}
		return lo, hi, true
	}
	lo, hi := min(a, c), max(a, c)
	if hi < len(e.text) {
		_, sz := utf8.DecodeRuneInString(e.text[hi:])
		hi += sz
	}
	if hi <= lo {
		return 0, 0, false
	}
	return lo, hi, true
}

func (e *axqlEditor) selectionRuneCount() int {
	lo, hi, ok := e.selectionRange()
	if !ok {
		return 0
	}
	return utf8.RuneCountInString(e.text[lo:hi])
}

func (e *axqlEditor) moveNormal(move func()) {
	move()
	e.cursor = clampVisualLinePos(e.text, e.cursor)
	e.visualAnchor = e.cursor
	e.preVisualCursor = e.cursor
}

func (e *axqlEditor) moveVisual(move func()) {
	before := e.cursor
	move()
	if e.cursor != before {
		e.visualSelected = true
		e.preVisualCursor = e.cursor
	}
}

func (e *axqlEditor) deleteSelection() bool {
	if e.mode == axqlModeNormal {
		if len(e.text) == 0 {
			return false
		}
		pos := clampByteCursor(e.text, e.cursor)
		if pos >= len(e.text) {
			return false
		}
		_, sz := utf8.DecodeRuneInString(e.text[pos:])
		e.text = e.text[:pos] + e.text[pos+sz:]
		e.cursor = clampVisualLinePos(e.text, pos)
		e.visualAnchor = e.cursor
		e.preVisualCursor = e.cursor
		e.errSpan = nil
		e.recomputeCompletions()
		return true
	}
	lo, hi, ok := e.selectionRange()
	if !ok {
		return false
	}
	if e.visualLine {
		if hi < len(e.text) {
			hi++
		} else if lo > 0 {
			lo--
		}
	}
	e.text = e.text[:lo] + e.text[hi:]
	e.cursor = clampVisualLinePos(e.text, lo)
	e.errSpan = nil
	e.enterNormal()
	return true
}

func (e *axqlEditor) changeSelection() bool {
	if e.mode == axqlModeNormal {
		if len(e.text) > 0 {
			pos := clampByteCursor(e.text, e.cursor)
			if pos < len(e.text) {
				_, sz := utf8.DecodeRuneInString(e.text[pos:])
				e.text = e.text[:pos] + e.text[pos+sz:]
				e.cursor = clampByteCursor(e.text, pos)
				e.errSpan = nil
				e.enterInsert()
				return true
			}
		}
		e.enterInsert()
		return false
	}
	lo, hi, ok := e.selectionRange()
	if ok {
		e.text = e.text[:lo] + e.text[hi:]
		e.cursor = clampByteCursor(e.text, lo)
		e.errSpan = nil
	}
	e.enterInsert()
	return ok
}

func (e *axqlEditor) openLineBelow() (inserted, limitHit bool) {
	if len(e.text)+1 > e.maxBytes() {
		return false, true
	}
	pos := clampByteCursor(e.text, e.cursor)
	lineEnd := len(e.text)
	if rel := strings.IndexByte(e.text[pos:], '\n'); rel >= 0 {
		lineEnd = pos + rel
	}
	e.text = e.text[:lineEnd] + "\n" + e.text[lineEnd:]
	e.cursor = lineEnd + 1
	e.errSpan = nil
	e.enterInsert()
	return true, false
}

func (e *axqlEditor) openLineAbove() (inserted, limitHit bool) {
	if len(e.text)+1 > e.maxBytes() {
		return false, true
	}
	pos := clampByteCursor(e.text, e.cursor)
	lineStart := strings.LastIndexByte(e.text[:pos], '\n') + 1
	e.text = e.text[:lineStart] + "\n" + e.text[lineStart:]
	e.cursor = lineStart
	e.errSpan = nil
	e.enterInsert()
	return true, false
}

func (e *axqlEditor) recomputeCompletions() {
	e.cursor = clampByteCursor(e.text, e.cursor)
	prevLabel := ""
	if e.compIdx >= 0 && e.compIdx < len(e.comp.Candidates) {
		prevLabel = e.comp.Candidates[e.compIdx].Label
	}
	res := axql.Complete(e.text, e.cursor)
	e.comp = res
	if len(res.Candidates) == 0 {
		e.compIdx, e.compTop = 0, 0
		return
	}
	if prevLabel != "" {
		if idx := slices.IndexFunc(res.Candidates, func(c axql.CompletionCandidate) bool { return c.Label == prevLabel }); idx >= 0 {
			e.compIdx = idx
			return
		}
	}
	e.compIdx = clamp(e.compIdx, 0, len(res.Candidates)-1)
	if e.compIdx >= len(res.Candidates) {
		e.compIdx = 0
	}
}

func (e *axqlEditor) acceptCompletion() (accepted, limitHit bool) {
	if len(e.comp.Candidates) == 0 {
		return false, false
	}
	idx := clamp(e.compIdx, 0, len(e.comp.Candidates)-1)
	cand := e.comp.Candidates[idx]
	start := clampByteCursor(e.text, e.comp.Replace.Start)
	end := clampByteCursor(e.text, e.comp.Replace.End)
	if end < start {
		end = start
	}
	ins := sanitizeAXQLQueryText(cand.InsertText)
	if len(e.text)-(end-start)+len(ins) > e.maxBytes() {
		return false, true
	}
	e.text = e.text[:start] + ins + e.text[end:]
	e.cursor = start + len(ins)
	e.errSpan = nil
	e.recomputeCompletions()
	return true, false
}

func (e *axqlEditor) stepCompletion(delta int) {
	n := len(e.comp.Candidates)
	if n == 0 {
		return
	}
	e.compIdx = (e.compIdx + delta%n + n) % n
}

func (e *axqlEditor) insertString(s string) (inserted, limitHit bool) {
	if s == "" {
		return false, false
	}
	s = sanitizeAXQLQueryText(s)
	if s == "" {
		return false, false
	}
	if len(e.text)+len(s) > e.maxBytes() {
		return false, true
	}
	pos := clampByteCursor(e.text, e.cursor)
	e.text = e.text[:pos] + s + e.text[pos:]
	e.cursor = pos + len(s)
	e.errSpan = nil
	e.recomputeCompletions()
	return true, false
}

func (e *axqlEditor) insertRune(r rune) (bool, bool) {
	if r == '\n' {
		return e.insertString("\n")
	}
	if isUnsafeTerminalRune(r) {
		return false, false
	}
	return e.insertString(string(r))
}

func (e *axqlEditor) deleteBefore() bool {
	pos := clampByteCursor(e.text, e.cursor)
	if pos == 0 {
		return false
	}
	_, sz := utf8.DecodeLastRuneInString(e.text[:pos])
	e.text = e.text[:pos-sz] + e.text[pos:]
	e.cursor = pos - sz
	e.errSpan = nil
	e.recomputeCompletions()
	return true
}

func (e *axqlEditor) deleteAt() bool {
	pos := clampByteCursor(e.text, e.cursor)
	if pos >= len(e.text) {
		return false
	}
	_, sz := utf8.DecodeRuneInString(e.text[pos:])
	e.text = e.text[:pos] + e.text[pos+sz:]
	e.errSpan = nil
	e.recomputeCompletions()
	return true
}

func (e *axqlEditor) deleteWordBefore() bool {
	pos := clampByteCursor(e.text, e.cursor)
	if pos == 0 {
		return false
	}
	start := pos
	for start > 0 {
		r, sz := utf8.DecodeLastRuneInString(e.text[:start])
		if r != ' ' && r != '\t' && r != '\n' {
			break
		}
		start -= sz
	}
	for start > 0 {
		r, sz := utf8.DecodeLastRuneInString(e.text[:start])
		if r == ' ' || r == '\t' || r == '\n' {
			break
		}
		start -= sz
	}
	if start == pos {
		return false
	}
	e.text = e.text[:start] + e.text[pos:]
	e.cursor = start
	e.errSpan = nil
	e.recomputeCompletions()
	return true
}

func (e *axqlEditor) deleteToLineStartOrClear() bool {
	pos := clampByteCursor(e.text, e.cursor)
	lineStart := strings.LastIndexByte(e.text[:pos], '\n') + 1
	if pos > lineStart {
		e.text = e.text[:lineStart] + e.text[pos:]
		e.cursor = lineStart
	} else if e.text != "" {
		e.text = ""
		e.cursor = 0
	} else {
		return false
	}
	e.errSpan = nil
	e.recomputeCompletions()
	return true
}

func (e *axqlEditor) deleteToLineEnd() bool {
	pos := clampByteCursor(e.text, e.cursor)
	if pos >= len(e.text) {
		return false
	}
	lineEnd := len(e.text)
	if rel := strings.IndexByte(e.text[pos:], '\n'); rel >= 0 {
		lineEnd = pos + rel
		if lineEnd == pos {
			lineEnd++ // delete the newline itself when at end of line
		}
	}
	e.text = e.text[:pos] + e.text[lineEnd:]
	e.errSpan = nil
	e.recomputeCompletions()
	return true
}

func (e *axqlEditor) moveLeft() {
	pos := clampByteCursor(e.text, e.cursor)
	if pos == 0 {
		return
	}
	_, sz := utf8.DecodeLastRuneInString(e.text[:pos])
	e.cursor = pos - sz
	e.recomputeCompletions()
}

func (e *axqlEditor) moveRight() {
	pos := clampByteCursor(e.text, e.cursor)
	if pos >= len(e.text) {
		return
	}
	_, sz := utf8.DecodeRuneInString(e.text[pos:])
	e.cursor = pos + sz
	e.recomputeCompletions()
}

func (e *axqlEditor) moveRightVisual() {
	pos := clampByteCursor(e.text, e.cursor)
	if pos >= len(e.text) {
		return
	}
	_, sz := utf8.DecodeRuneInString(e.text[pos:])
	e.cursor = clampVisualPos(e.text, pos+sz)
	e.recomputeCompletions()
}

func (e *axqlEditor) moveHome() {
	pos := clampByteCursor(e.text, e.cursor)
	e.cursor = strings.LastIndexByte(e.text[:pos], '\n') + 1
	e.recomputeCompletions()
}

func (e *axqlEditor) moveFirstNonBlank() {
	lines := splitAXQLLines(e.text)
	pos := clampByteCursor(e.text, e.cursor)
	for _, ln := range lines {
		if pos >= ln.start && pos <= ln.end {
			off := 0
			for off < len(ln.text) {
				r, sz := utf8.DecodeRuneInString(ln.text[off:])
				if r != ' ' && r != '\t' {
					break
				}
				off += sz
			}
			target := ln.start + off
			if e.mode == axqlModeVisual && len(ln.text) > 0 && target == ln.end {
				_, sz := utf8.DecodeLastRuneInString(ln.text)
				target = ln.end - sz
			}
			e.cursor = target
			e.recomputeCompletions()
			return
		}
	}
}

func (e *axqlEditor) moveEnd() {
	pos := clampByteCursor(e.text, e.cursor)
	if rel := strings.IndexByte(e.text[pos:], '\n'); rel >= 0 {
		e.cursor = pos + rel
	} else {
		e.cursor = len(e.text)
	}
	e.recomputeCompletions()
}

func (e *axqlEditor) moveEndVisual() {
	lines := splitAXQLLines(e.text)
	pos := clampByteCursor(e.text, e.cursor)
	for _, ln := range lines {
		if pos >= ln.start && pos <= ln.end {
			if len(ln.text) > 0 {
				_, sz := utf8.DecodeLastRuneInString(ln.text)
				e.cursor = ln.end - sz
			} else {
				e.cursor = ln.start
			}
			e.recomputeCompletions()
			return
		}
	}
}

func (e *axqlEditor) moveLine(delta int) bool {
	lines := splitAXQLLines(e.text)
	if len(lines) <= 1 {
		return false
	}
	pos := clampByteCursor(e.text, e.cursor)
	curLine := 0
	for i, ln := range lines {
		if pos >= ln.start && pos <= ln.end {
			curLine = i
			break
		}
	}
	target := clamp(curLine+delta, 0, len(lines)-1)
	if target == curLine {
		return false
	}
	runeCol := utf8.RuneCountInString(e.text[lines[curLine].start:pos])
	dst := lines[target]
	offset := 0
	seen := 0
	for offset < len(dst.text) && seen < runeCol {
		_, sz := utf8.DecodeRuneInString(dst.text[offset:])
		offset += sz
		seen++
	}
	if e.mode == axqlModeVisual && len(dst.text) > 0 && offset == len(dst.text) {
		_, sz := utf8.DecodeLastRuneInString(dst.text)
		offset -= sz
	}
	e.cursor = dst.start + offset
	e.recomputeCompletions()
	return true
}

func (e *axqlEditor) moveBufferStart() {
	e.cursor = 0
	e.recomputeCompletions()
}

func (e *axqlEditor) moveBufferEndVisual() {
	lines := splitAXQLLines(e.text)
	last := lines[len(lines)-1]
	e.cursor = last.start
	e.moveFirstNonBlank()
}

func (e *axqlEditor) isMultiline() bool {
	return strings.ContainsRune(e.text, '\n')
}
