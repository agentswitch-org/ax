package ternchat

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/stencil-hq/tern/sdk/go/tern"
)

const maxUndoSnapshots = 100

type draftSnapshot struct {
	text   []rune
	cursor int
}

// editorState owns the Tern native chat composer draft completely independently
// of the shared PTY until an explicit guarded submit succeeds.
type editorState struct {
	buf    []rune
	cursor int
	undo   []draftSnapshot
}

func (e *editorState) Text() string {
	return string(e.buf)
}

func (e *editorState) Empty() bool {
	return len(e.buf) == 0
}

func (e *editorState) Set(text string) {
	e.pushUndo()
	e.buf = []rune(text)
	e.cursor = len(e.buf)
}

func (e *editorState) Clear() {
	if len(e.buf) == 0 {
		e.cursor = 0
		return
	}
	e.pushUndo()
	e.buf = nil
	e.cursor = 0
}

// CursorUTF16 returns the caret offset in UTF-16 code units as required by TSP.
func (e *editorState) CursorUTF16() int {
	return runesUTF16Len(e.buf[:min(max(e.cursor, 0), len(e.buf))])
}

// UTF16Len returns the full buffer length in UTF-16 code units.
func (e *editorState) UTF16Len() int {
	return runesUTF16Len(e.buf)
}

func (e *editorState) pushUndo() {
	snap := draftSnapshot{text: slices.Clone(e.buf), cursor: e.cursor}
	if len(e.undo) > 0 && slices.Equal(e.undo[len(e.undo)-1].text, snap.text) && e.undo[len(e.undo)-1].cursor == snap.cursor {
		return
	}
	e.undo = append(e.undo, snap)
	if len(e.undo) > maxUndoSnapshots {
		e.undo = e.undo[len(e.undo)-maxUndoSnapshots:]
	}
}

// Undo restores the most recent draft snapshot.
func (e *editorState) Undo() bool {
	if len(e.undo) == 0 {
		return false
	}
	last := e.undo[len(e.undo)-1]
	e.undo = e.undo[:len(e.undo)-1]
	e.buf = last.text
	e.cursor = min(max(last.cursor, 0), len(e.buf))
	return true
}

// ApplyEdit applies a Tern native editing event measured in UTF-16 offsets.
// Per TSP spec, events whose Len disagrees with current text length (stale
// against keys already applied) are ignored cleanly.
func (e *editorState) ApplyEdit(ev *tern.Edit) bool {
	if ev == nil {
		return false
	}
	curLen := e.UTF16Len()
	if ev.Len != curLen {
		return false
	}
	from := max(0, min(ev.From, curLen))
	to := max(from, min(ev.To, curLen))
	fromIdx := utf16OffsetToRuneIndex(e.buf, from)
	toIdx := utf16OffsetToRuneIndex(e.buf, to)

	// Pure caret placement (from == to and empty replacement text) does not push undo.
	if fromIdx == toIdx && ev.Text == "" {
		nextCur := utf16OffsetToRuneIndex(e.buf, max(0, min(ev.Cursor, curLen)))
		changed := nextCur != e.cursor
		e.cursor = nextCur
		return changed
	}

	e.pushUndo()
	insert := sanitizeInsert(ev.Text)
	next := make([]rune, 0, len(e.buf)-(toIdx-fromIdx)+len(insert))
	next = append(next, e.buf[:fromIdx]...)
	next = append(next, insert...)
	next = append(next, e.buf[toIdx:]...)
	e.buf = next
	nextLen := runesUTF16Len(e.buf)
	e.cursor = utf16OffsetToRuneIndex(e.buf, max(0, min(ev.Cursor, nextLen)))
	return true
}

// Insert writes sanitized text (typed characters or paste) at the caret.
func (e *editorState) Insert(s string) bool {
	insert := sanitizeInsert(s)
	if len(insert) == 0 {
		return false
	}
	e.pushUndo()
	cur := min(max(e.cursor, 0), len(e.buf))
	next := make([]rune, 0, len(e.buf)+len(insert))
	next = append(next, e.buf[:cur]...)
	next = append(next, insert...)
	next = append(next, e.buf[cur:]...)
	e.buf = next
	e.cursor = cur + len(insert)
	return true
}

// HandleKey applies ordinary editing keys to the composer draft. It returns
// true if the draft or caret changed.
func (e *editorState) HandleKey(k tern.Key) bool {
	switch {
	case k.Name == "paste":
		return e.Insert(k.Text)
	case k.Is("shift+enter"), k.Is("alt+enter"), k.Is("ctrl+j"):
		return e.Insert("\n")
	case k.Is("backspace"):
		if e.cursor <= 0 {
			return false
		}
		e.pushUndo()
		e.buf = append(e.buf[:e.cursor-1], e.buf[e.cursor:]...)
		e.cursor--
		return true
	case k.Is("delete"):
		if e.cursor >= len(e.buf) {
			return false
		}
		e.pushUndo()
		e.buf = append(e.buf[:e.cursor], e.buf[e.cursor+1:]...)
		return true
	case k.Is("ctrl+w"), k.Is("alt+backspace"):
		return e.deleteWordBack()
	case k.Is("ctrl+u"):
		return e.deleteToLineStart()
	case k.Is("ctrl+k"):
		return e.deleteToLineEnd()
	case k.Is("left"):
		if e.cursor > 0 {
			e.cursor--
			return true
		}
		return false
	case k.Is("right"):
		if e.cursor < len(e.buf) {
			e.cursor++
			return true
		}
		return false
	case k.Is("alt+left"), k.Is("ctrl+left"):
		next := e.prevWordOffset()
		if next != e.cursor {
			e.cursor = next
			return true
		}
		return false
	case k.Is("alt+right"), k.Is("ctrl+right"):
		next := e.nextWordOffset()
		if next != e.cursor {
			e.cursor = next
			return true
		}
		return false
	case k.Is("up"):
		return e.moveLine(-1)
	case k.Is("down"):
		return e.moveLine(1)
	case k.Is("home"), k.Is("ctrl+a"):
		start := e.lineStart(e.cursor)
		if start != e.cursor {
			e.cursor = start
			return true
		}
		return false
	case k.Is("end"), k.Is("ctrl+e"):
		end := e.lineEnd(e.cursor)
		if end != e.cursor {
			e.cursor = end
			return true
		}
		return false
	case k.Is("tab"):
		return e.Insert("  ")
	case k.Text != "" && !k.Ctrl && !k.Alt && !k.Meta:
		return e.Insert(k.Text)
	default:
		return false
	}
}

func (e *editorState) lineStart(pos int) int {
	for pos > 0 && e.buf[pos-1] != '\n' {
		pos--
	}
	return pos
}

func (e *editorState) lineEnd(pos int) int {
	for pos < len(e.buf) && e.buf[pos] != '\n' {
		pos++
	}
	return pos
}

func (e *editorState) moveLine(delta int) bool {
	start := e.lineStart(e.cursor)
	col := e.cursor - start
	if delta < 0 {
		if start == 0 {
			return false
		}
		prevEnd := start - 1
		prevStart := e.lineStart(prevEnd)
		e.cursor = min(prevStart+col, prevEnd)
		return true
	}
	end := e.lineEnd(e.cursor)
	if end >= len(e.buf) {
		return false
	}
	nextStart := end + 1
	nextEnd := e.lineEnd(nextStart)
	e.cursor = min(nextStart+col, nextEnd)
	return true
}

func (e *editorState) prevWordOffset() int {
	i := e.cursor
	for i > 0 && unicode.IsSpace(e.buf[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(e.buf[i-1]) {
		i--
	}
	return i
}

func (e *editorState) nextWordOffset() int {
	i := e.cursor
	for i < len(e.buf) && !unicode.IsSpace(e.buf[i]) {
		i++
	}
	for i < len(e.buf) && unicode.IsSpace(e.buf[i]) {
		i++
	}
	return i
}

func (e *editorState) deleteWordBack() bool {
	if e.cursor == 0 {
		return false
	}
	prev := e.prevWordOffset()
	if prev == e.cursor {
		return false
	}
	e.pushUndo()
	e.buf = append(e.buf[:prev], e.buf[e.cursor:]...)
	e.cursor = prev
	return true
}

func (e *editorState) deleteToLineStart() bool {
	start := e.lineStart(e.cursor)
	if start == e.cursor {
		return false
	}
	e.pushUndo()
	e.buf = append(e.buf[:start], e.buf[e.cursor:]...)
	e.cursor = start
	return true
}

func (e *editorState) deleteToLineEnd() bool {
	end := e.lineEnd(e.cursor)
	if end == e.cursor {
		return false
	}
	e.pushUndo()
	e.buf = append(e.buf[:e.cursor], e.buf[end:]...)
	return true
}

func sanitizeInsert(s string) []rune {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	out := make([]rune, 0, len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			out = append(out, r)
		}
	}
	return out
}

func runesUTF16Len(rs []rune) int {
	n := 0
	for _, r := range rs {
		if r > 0xffff {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func utf16OffsetToRuneIndex(rs []rune, off int) int {
	if off <= 0 {
		return 0
	}
	units := 0
	for i, r := range rs {
		step := 1
		if r > 0xffff {
			step = 2
		}
		if units+step > off {
			return i
		}
		units += step
		if units == off {
			return i + 1
		}
	}
	return len(rs)
}

// validateComposerPrompt validates text before guarded PTY submission.
// Slash commands (/model, /new, /permissions, ...) and shell escapes (!cmd)
// require the real interactive terminal (Ctrl+T) so native pickers and modals
// are never driven blind. Embedded control characters (including ESC) and
// trailing backslash line continuations are also rejected fail-closed.
func validateComposerPrompt(raw string) (string, string) {
	if !utf8.ValidString(raw) {
		return "", "Prompt contains invalid UTF-8"
	}
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	raw = strings.ReplaceAll(raw, "\r", "\n")
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", "Empty prompt"
	}
	if len(text) > service.MaxDraftBytes {
		return "", fmt.Sprintf("Prompt exceeds %d byte limit", service.MaxDraftBytes)
	}
	for _, r := range text {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || r == '\u2028' || r == '\u2029') {
			return "", "Prompt contains unsupported control characters; use Terminal (Ctrl+T) if needed"
		}
		if unicode.Is(unicode.Cf, r) {
			return "", "Prompt contains unsupported format characters"
		}
	}
	if text[0] == '/' || text[0] == '!' {
		return "", "Slash and shell commands run in the real terminal — press Ctrl+T (or click Terminal)"
	}
	if text[len(text)-1] == '\\' {
		return "", "Trailing backslash continues a PTY line; remove it or send from Terminal (Ctrl+T)"
	}
	return text, ""
}
