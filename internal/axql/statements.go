package axql

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// MaxScriptStatements bounds the number of non-empty statements extracted
	// from a single script or selection so execution fails fast instead of doing
	// unbounded work or silently dropping trailing statements.
	MaxScriptStatements = 32

	// MaxScriptBytes bounds the total UTF-8 byte length accepted by statement
	// splitting helpers. Individual statements remain subject to
	// DefaultLimits().MaxQueryBytes when parsed.
	MaxScriptBytes = 64 * 1024
)

// StatementSlice locates one non-empty AXQL statement within a larger source
// buffer using the engine's canonical lexer rules (quotes, escape strings,
// quoted identifiers, and line/block comments).
type StatementSlice struct {
	Index      int    // 0-based document-order index among non-empty statements
	Text       string // exact source slice input[Span.Start:Span.End]
	Span       Span   // half-open UTF-8 byte span of statement content in input
	FullSpan   Span   // half-open UTF-8 byte span through terminating ';' if present
	Terminated bool   // true when terminated by a top-level ';' delimiter
}

type scannedScript struct {
	statements      []StatementSlice
	delimiters      []Span // all top-level ';' spans in document order
	emptyDelimiters []Span // top-level ';' spans with no preceding statement content
}

// SplitStatements splits input into non-empty AXQL statements in document order
// using the canonical lexer. Empty delimiters (such as standalone or repeated
// semicolons) and comment-only segments are ignored. Exceeding MaxScriptBytes
// or MaxScriptStatements fails fast with a structured *Error rather than
// silently dropping statements.
func SplitStatements(input string) ([]StatementSlice, error) {
	sc, err := scanScript(input, MaxScriptStatements)
	if err != nil {
		return nil, err
	}
	return sc.statements, nil
}

// StatementAt returns the complete non-empty statement at cursorByte within
// input (clamped to a valid UTF-8 rune boundary). It handles multiline
// statements from any line (including internal blank lines and standalone
// semicolon lines), multiple statements on the same line, and an unterminated
// final statement. Blank or comment-only lines outside a statement and empty
// delimiters return ok=false so no unexpected neighboring statement is run.
func StatementAt(input string, cursorByte int) (StatementSlice, bool, error) {
	sc, err := scanScript(input, MaxScriptStatements)
	if err != nil {
		return StatementSlice{}, false, err
	}
	stmts := sc.statements
	if len(stmts) == 0 {
		return StatementSlice{}, false, nil
	}

	pos := clampUTF8Offset(input, cursorByte)

	// 1. Direct hit inside a statement's content span (inclusive of endpoints
	// and any internal blank lines or comments inside a multiline statement).
	for _, s := range stmts {
		if pos >= s.Span.Start && pos <= s.Span.End {
			return s, true, nil
		}
	}

	// 2. Never execute when cursor sits on or touches an empty delimiter
	// (checked before previous FullSpan.End so touching ";;" rejects the
	// second empty ';' while an immediately adjacent next statement on 'S'
	// still matched in step 1).
	for _, d := range sc.emptyDelimiters {
		if pos >= d.Start && pos <= d.End {
			return StatementSlice{}, false, nil
		}
	}

	// 3. Between a statement's last token and its terminating ';', on that ';',
	// or immediately after it (handles standalone semicolon lines).
	for _, s := range stmts {
		if s.Terminated && pos > s.Span.End && pos <= s.FullSpan.End {
			return s, true, nil
		}
	}

	hasDelimiterBetween := func(lo, hi int) bool {
		for _, d := range sc.delimiters {
			if d.Start >= lo && d.Start < hi {
				return true
			}
		}
		return false
	}

	lineStart := strings.LastIndexByte(input[:pos], '\n') + 1

	// 4. Trailing whitespace or same-line comment after a statement on its own
	// end line (without crossing a newline, another statement, or any ';').
	for i, s := range stmts {
		if pos > s.FullSpan.End {
			if i+1 < len(stmts) && pos >= stmts[i+1].Span.Start {
				continue
			}
			if !strings.ContainsRune(input[s.FullSpan.End:pos], '\n') && !hasDelimiterBetween(s.FullSpan.End, pos) {
				return s, true, nil
			}
		}
	}

	// 5. Leading indentation or same-line comment before a statement on its own
	// start line (without crossing a newline or any ';' on that line).
	for _, s := range stmts {
		if pos < s.Span.Start && !strings.ContainsRune(input[pos:s.Span.Start], '\n') {
			if !hasDelimiterBetween(lineStart, s.Span.Start) {
				return s, true, nil
			}
			break
		}
	}

	// 6. Outside any statement (blank line, standalone comment line, or empty delimiter region).
	return StatementSlice{}, false, nil
}

// activeStatementBounds returns the byte slice [start, end) of the statement
// slot containing cursorByte for schema-driven completion. It never crosses
// top-level ';' delimiters except when cursorByte touches the terminating ';'
// with no following whitespace/text (preserving post-semicolon quiet state).
func activeStatementBounds(input string, cursorByte int) (start, end int) {
	pos := clampUTF8Offset(input, cursorByte)
	sc, _ := scanScript(input, 0) // unbounded scan for completion context
	if len(sc.delimiters) == 0 {
		return 0, len(input)
	}

	start = 0
	end = len(input)
	for _, d := range sc.delimiters {
		if d.End <= pos {
			if d.End == pos {
				end = d.End
				break
			}
			start = d.End
			continue
		}
		if d.Start >= pos {
			end = d.Start
		} else {
			end = d.End
		}
		break
	}
	if start > pos {
		start = pos
	}
	if end < pos {
		end = pos
	}
	return start, end
}

func clampUTF8Offset(s string, pos int) int {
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

func scanScript(input string, maxStatements int) (scannedScript, error) {
	maxBytes := 0
	maxTokens := 0
	if maxStatements > 0 {
		maxBytes = MaxScriptBytes
		maxTokens = maxStatements * DefaultLimits().MaxTokens
	}
	tokens, err := lexWithMode(input, maxBytes, maxTokens, lexScript)
	if err != nil {
		return scannedScript{}, err
	}

	var out scannedScript
	hasContent := false
	contentStart := 0
	contentEnd := 0

	emitStatement := func(fullEnd int, terminated bool) error {
		if !hasContent {
			return nil
		}
		if maxStatements > 0 && len(out.statements) >= maxStatements {
			return singleDiagError(
				DiagLimit,
				"ERR_TOO_MANY_STATEMENTS",
				fmt.Sprintf("input contains more than the maximum of %d statements", maxStatements),
				Span{Start: contentStart, End: contentEnd},
				"select and run fewer statements at once",
			)
		}
		out.statements = append(out.statements, StatementSlice{
			Index:      len(out.statements),
			Text:       input[contentStart:contentEnd],
			Span:       Span{Start: contentStart, End: contentEnd},
			FullSpan:   Span{Start: contentStart, End: fullEnd},
			Terminated: terminated,
		})
		hasContent = false
		contentStart, contentEnd = 0, 0
		return nil
	}

	for _, tok := range tokens {
		if tok.kind == tokEOF {
			break
		}
		if tok.kind == tokSemi {
			out.delimiters = append(out.delimiters, tok.span)
			if !hasContent {
				out.emptyDelimiters = append(out.emptyDelimiters, tok.span)
				continue
			}
			if err := emitStatement(tok.span.End, true); err != nil {
				return scannedScript{}, err
			}
			continue
		}
		if !hasContent {
			hasContent = true
			contentStart = tok.span.Start
		}
		contentEnd = tok.span.End
	}

	if err := emitStatement(contentEnd, false); err != nil {
		return scannedScript{}, err
	}
	return out, nil
}
