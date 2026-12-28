package axql

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

type tokenKind uint8

const (
	tokEOF tokenKind = iota
	tokIdent
	tokQuotedIdent
	tokString
	tokLikePattern
	tokInt
	tokFloat

	tokComma
	tokDot
	tokLParen
	tokRParen
	tokStar
	tokSemi

	tokEq
	tokNeq
	tokLt
	tokLte
	tokGt
	tokGte
	tokPlus
	tokMinus

	// Reserved keywords
	tokSelect
	tokFrom
	tokWhere
	tokOrder
	tokBy
	tokLimit
	tokOffset
	tokUpdate
	tokDelete
	tokCreate
	tokSet
	tokAnd
	tokOr
	tokNot
	tokIs
	tokNull
	tokTrue
	tokFalse
	tokLike
	tokILike
	tokIn
	tokBetween
	tokAs
	tokEscape
	tokJoin
	tokInner
	tokLeft
	tokOuter
	tokHaving
	tokQualify
	tokOver
	tokPartition
	tokDistinct

	// Used only by tolerant completion lexer for unterminated literals.
	tokUnterminatedString
	// Used only by canonical script splitter to preserve stray bytes/comments
	// as statement content so strict parsing reports exact diagnostics.
	tokRaw
)

type lexMode uint8

const (
	lexStrict lexMode = iota
	lexTolerant
	lexScript
)

type token struct {
	kind tokenKind
	date dateOperand // set only when folding expressions for SQLite
	lit  string      // decoded literal for strings/quoted idents, raw text otherwise
	raw  string      // raw slice in source
	span Span
}

var reservedKeywords = map[string]tokenKind{
	"SELECT":    tokSelect,
	"FROM":      tokFrom,
	"WHERE":     tokWhere,
	"ORDER":     tokOrder,
	"BY":        tokBy,
	"LIMIT":     tokLimit,
	"OFFSET":    tokOffset,
	"UPDATE":    tokUpdate,
	"DELETE":    tokDelete,
	"CREATE":    tokCreate,
	"SET":       tokSet,
	"AND":       tokAnd,
	"OR":        tokOr,
	"NOT":       tokNot,
	"IS":        tokIs,
	"NULL":      tokNull,
	"TRUE":      tokTrue,
	"FALSE":     tokFalse,
	"LIKE":      tokLike,
	"ILIKE":     tokILike,
	"IN":        tokIn,
	"BETWEEN":   tokBetween,
	"AS":        tokAs,
	"ESCAPE":    tokEscape,
	"JOIN":      tokJoin,
	"INNER":     tokInner,
	"LEFT":      tokLeft,
	"OUTER":     tokOuter,
	"HAVING":    tokHaving,
	"QUALIFY":   tokQualify,
	"OVER":      tokOver,
	"PARTITION": tokPartition,
	"DISTINCT":  tokDistinct,
}

func (k tokenKind) isReservedKeyword() bool {
	return k >= tokSelect && k <= tokDistinct
}

func (k tokenKind) describe() string {
	switch k {
	case tokEOF:
		return "end of query"
	case tokIdent, tokQuotedIdent:
		return "identifier"
	case tokString:
		return "string literal"
	case tokLikePattern:
		return "LIKE pattern"
	case tokInt:
		return "integer literal"
	case tokFloat:
		return "decimal literal"
	case tokComma:
		return "','"
	case tokDot:
		return "'.'"
	case tokLParen:
		return "'('"
	case tokRParen:
		return "')'"
	case tokStar:
		return "'*'"
	case tokSemi:
		return "';'"
	case tokEq:
		return "'='"
	case tokNeq:
		return "'!='"
	case tokLt:
		return "'<'"
	case tokLte:
		return "'<='"
	case tokGt:
		return "'>'"
	case tokGte:
		return "'>='"
	case tokPlus:
		return "'+'"
	case tokMinus:
		return "'-'"
	case tokSelect:
		return "SELECT"
	case tokFrom:
		return "FROM"
	case tokWhere:
		return "WHERE"
	case tokOrder:
		return "ORDER"
	case tokBy:
		return "BY"
	case tokLimit:
		return "LIMIT"
	case tokOffset:
		return "OFFSET"
	case tokUpdate:
		return "UPDATE"
	case tokDelete:
		return "DELETE"
	case tokCreate:
		return "CREATE"
	case tokSet:
		return "SET"
	case tokAnd:
		return "AND"
	case tokOr:
		return "OR"
	case tokNot:
		return "NOT"
	case tokIs:
		return "IS"
	case tokNull:
		return "NULL"
	case tokTrue:
		return "TRUE"
	case tokFalse:
		return "FALSE"
	case tokLike:
		return "LIKE"
	case tokILike:
		return "ILIKE"
	case tokIn:
		return "IN"
	case tokBetween:
		return "BETWEEN"
	case tokAs:
		return "AS"
	case tokEscape:
		return "ESCAPE"
	case tokJoin:
		return "JOIN"
	case tokInner:
		return "INNER"
	case tokLeft:
		return "LEFT"
	case tokOuter:
		return "OUTER"
	case tokHaving:
		return "HAVING"
	case tokQualify:
		return "QUALIFY"
	case tokOver:
		return "OVER"
	case tokPartition:
		return "PARTITION"
	case tokDistinct:
		return "DISTINCT"
	default:
		return "token"
	}
}

func lex(input string, limits Limits, tolerant bool) ([]token, error) {
	mode := lexStrict
	if tolerant {
		mode = lexTolerant
	}
	return lexWithMode(input, limits.MaxQueryBytes, limits.MaxTokens, mode)
}

func lexWithMode(input string, maxBytes, maxTokens int, mode lexMode) ([]token, error) {
	tolerant := mode != lexStrict
	if maxBytes > 0 && len(input) > maxBytes {
		msg := fmt.Sprintf("query length %d bytes exceeds limit of %d bytes", len(input), maxBytes)
		hint := "shorten the query or simplify the predicate"
		if mode == lexScript {
			msg = fmt.Sprintf("script length %d bytes exceeds limit of %d bytes", len(input), maxBytes)
			hint = "shorten the script or select fewer statements"
		}
		return nil, singleDiagError(
			DiagLimit,
			"ERR_QUERY_TOO_LONG",
			msg,
			Span{Start: maxBytes, End: len(input)},
			hint,
		)
	}
	if mode == lexStrict && !utf8.ValidString(input) {
		return nil, singleDiagError(
			DiagSyntax,
			"ERR_INVALID_UTF8",
			"query contains invalid UTF-8 bytes",
			Span{Start: 0, End: len(input)},
			"",
		)
	}

	tokens := make([]token, 0, min(64, len(input)/3+4))
	pos := 0
	n := len(input)

	push := func(tok token) error {
		if maxTokens > 0 && len(tokens) >= maxTokens {
			return singleDiagError(
				DiagLimit,
				"ERR_TOO_MANY_TOKENS",
				fmt.Sprintf("query exceeds maximum token limit of %d", maxTokens),
				tok.span,
				"simplify the query",
			)
		}
		tokens = append(tokens, tok)
		return nil
	}

	for pos < n {
		ch := input[pos]

		// Skip ASCII whitespace.
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}

		// Reject NUL bytes explicitly (preserve as tokRaw in script mode so
		// strict parsing surfaces ERR_NUL_BYTE rather than dropping it).
		if ch == 0 {
			if mode == lexScript {
				if err := push(token{kind: tokRaw, raw: input[pos : pos+1], span: Span{Start: pos, End: pos + 1}}); err != nil {
					return nil, err
				}
				pos++
				continue
			}
			if tolerant {
				pos++
				continue
			}
			return nil, singleDiagError(DiagSyntax, "ERR_NUL_BYTE", "query contains a NUL byte", Span{Start: pos, End: pos + 1}, "")
		}

		// Line comment: -- ...
		if ch == '-' && pos+1 < n && input[pos+1] == '-' {
			pos += 2
			for pos < n && input[pos] != '\n' {
				pos++
			}
			continue
		}

		// Block comment: /* ... */
		if ch == '/' && pos+1 < n && input[pos+1] == '*' {
			start := pos
			pos += 2
			closed := false
			for pos+1 < n {
				if input[pos] == '*' && input[pos+1] == '/' {
					pos += 2
					closed = true
					break
				}
				pos++
			}
			if !closed {
				if mode == lexScript {
					if err := push(token{kind: tokRaw, raw: input[start:n], span: Span{Start: start, End: n}}); err != nil {
						return nil, err
					}
					break
				}
				if tolerant {
					break
				}
				return nil, singleDiagError(DiagSyntax, "ERR_UNTERMINATED_COMMENT", "unterminated block comment", Span{Start: start, End: n}, "close comment with */")
			}
			continue
		}

		start := pos

		// Context-sensitive bare LIKE/ILIKE wildcard pattern (immediately after
		// LIKE or ILIKE, skipping whitespace and comments). Outside LIKE/ILIKE,
		// '%' is never lexed as a bare pattern so other SQL syntax stays intact.
		if len(tokens) > 0 && (tokens[len(tokens)-1].kind == tokLike || tokens[len(tokens)-1].kind == tokILike) {
			if shouldLexBareLikePattern(input, pos) {
				tok, nextPos, err := lexLikePattern(input, pos, mode)
				if err != nil {
					return nil, err
				}
				pos = nextPos
				if err := push(tok); err != nil {
					return nil, err
				}
				continue
			}
		}

		// Escape string literal: E'...' or e'...'
		if (ch == 'E' || ch == 'e') && pos+1 < n && input[pos+1] == '\'' {
			tok, nextPos, err := lexString(input, pos+1, start, true, tolerant)
			if err != nil {
				return nil, err
			}
			pos = nextPos
			if err := push(tok); err != nil {
				return nil, err
			}
			continue
		}

		// Standard SQL string literal: '...' with '' escaping single quotes.
		if ch == '\'' {
			tok, nextPos, err := lexString(input, pos, start, false, tolerant)
			if err != nil {
				return nil, err
			}
			pos = nextPos
			if err := push(tok); err != nil {
				return nil, err
			}
			continue
		}

		// Double-quoted identifier: "..." with "" escaping double quotes.
		if ch == '"' {
			tok, nextPos, err := lexQuotedIdent(input, pos, tolerant)
			if err != nil {
				return nil, err
			}
			pos = nextPos
			if err := push(tok); err != nil {
				return nil, err
			}
			continue
		}

		// Integer or ordinary finite decimal literal (digits or digits.digits).
		if isDigit(ch) {
			for pos < n && isDigit(input[pos]) {
				pos++
			}
			kind := tokInt
			if pos < n && input[pos] == '.' {
				if pos+1 < n && isDigit(input[pos+1]) {
					pos++ // consume '.'
					for pos < n && isDigit(input[pos]) {
						pos++
					}
					kind = tokFloat
					if pos < n && (input[pos] == '.' || isIdentStart(input[pos])) {
						end := pos
						for end < n && (isIdentContinue(input[end]) || input[end] == '.') {
							end++
						}
						if !tolerant {
							return nil, singleDiagError(
								DiagSyntax,
								"ERR_INVALID_NUMBER",
								fmt.Sprintf("invalid numeric literal %q", input[start:end]),
								Span{Start: start, End: end},
								"use an integer or ordinary finite decimal literal such as 1.5",
							)
						}
						pos = end
					}
				} else {
					end := pos + 1
					for end < n && (isIdentContinue(input[end]) || input[end] == '.') {
						end++
					}
					if !tolerant {
						return nil, singleDiagError(
							DiagSyntax,
							"ERR_INVALID_NUMBER",
							fmt.Sprintf("invalid numeric literal %q", input[start:end]),
							Span{Start: start, End: end},
							"decimal literals require digits on both sides of '.' (for example 1.0 or 0.5)",
						)
					}
					pos = end
					kind = tokFloat
				}
			} else if pos < n && isIdentStart(input[pos]) {
				end := pos
				for end < n && (isIdentContinue(input[end]) || input[end] == '.') {
					end++
				}
				if !tolerant {
					return nil, singleDiagError(
						DiagSyntax,
						"ERR_INVALID_NUMBER",
						fmt.Sprintf("invalid numeric token %q", input[start:end]),
						Span{Start: start, End: end},
						"use an integer or ordinary finite decimal literal such as 1.5",
					)
				}
				pos = end
			}
			raw := input[start:pos]
			if err := push(token{kind: kind, lit: raw, raw: raw, span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
			continue
		}

		// Unquoted identifier or keyword.
		if isIdentStart(ch) {
			for pos < n && isIdentContinue(input[pos]) {
				pos++
			}
			raw := input[start:pos]
			upper := strings.ToUpper(raw)
			kind := tokIdent
			if kw, ok := reservedKeywords[upper]; ok {
				kind = kw
			}
			if err := push(token{kind: kind, lit: raw, raw: raw, span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
			continue
		}

		// Keep SQLite operators atomic when rendering a token stream. Do not
		// turn a stray wildcard at the start of an expression into modulo.
		op := ""
		switch {
		case strings.HasPrefix(input[pos:], "->>"):
			op = "->>"
		case pos+1 < n && (input[pos:pos+2] == "->" || input[pos:pos+2] == "||" || input[pos:pos+2] == "==" || input[pos:pos+2] == "<<" || input[pos:pos+2] == ">>"):
			op = input[pos : pos+2]
		case strings.ContainsRune("/|&~", rune(ch)):
			op = input[pos : pos+1]
		case ch == '%' && len(tokens) > 0:
			switch tokens[len(tokens)-1].kind {
			case tokInt, tokFloat, tokRParen, tokIdent, tokQuotedIdent:
				op = "%"
			}
		}
		if op != "" {
			pos += len(op)
			if err := push(token{kind: tokRaw, lit: op, raw: op, span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
			continue
		}

		// Two-character and single-character punctuation/operators.
		switch ch {
		case ',':
			pos++
			if err := push(token{kind: tokComma, lit: ",", raw: ",", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '.':
			if pos+1 < n && isDigit(input[pos+1]) {
				pos++
				for pos < n && isDigit(input[pos]) {
					pos++
				}
				raw := input[start:pos]
				if err := push(token{kind: tokFloat, lit: raw, raw: raw, span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
				continue
			}
			pos++
			if err := push(token{kind: tokDot, lit: ".", raw: ".", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '(':
			pos++
			if err := push(token{kind: tokLParen, lit: "(", raw: "(", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case ')':
			pos++
			if err := push(token{kind: tokRParen, lit: ")", raw: ")", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '*':
			pos++
			if err := push(token{kind: tokStar, lit: "*", raw: "*", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case ';':
			pos++
			if err := push(token{kind: tokSemi, lit: ";", raw: ";", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '+':
			pos++
			if err := push(token{kind: tokPlus, lit: "+", raw: "+", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '-':
			pos++
			if err := push(token{kind: tokMinus, lit: "-", raw: "-", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '=':
			pos++
			if err := push(token{kind: tokEq, lit: "=", raw: "=", span: Span{Start: start, End: pos}}); err != nil {
				return nil, err
			}
		case '!':
			if pos+1 < n && input[pos+1] == '=' {
				pos += 2
				if err := push(token{kind: tokNeq, lit: "!=", raw: "!=", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
				continue
			}
			if mode == lexScript {
				pos++
				if err := push(token{kind: tokRaw, raw: "!", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
				continue
			}
			if tolerant {
				pos++
				continue
			}
			return nil, singleDiagError(DiagSyntax, "ERR_UNEXPECTED_CHAR", "unexpected '!'", Span{Start: start, End: start + 1}, "use '!=' or NOT")
		case '<':
			if pos+1 < n && input[pos+1] == '=' {
				pos += 2
				if err := push(token{kind: tokLte, lit: "<=", raw: "<=", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
			} else if pos+1 < n && input[pos+1] == '>' {
				pos += 2
				if err := push(token{kind: tokNeq, lit: "<>", raw: "<>", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
			} else {
				pos++
				if err := push(token{kind: tokLt, lit: "<", raw: "<", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
			}
		case '>':
			if pos+1 < n && input[pos+1] == '=' {
				pos += 2
				if err := push(token{kind: tokGte, lit: ">=", raw: ">=", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
			} else {
				pos++
				if err := push(token{kind: tokGt, lit: ">", raw: ">", span: Span{Start: start, End: pos}}); err != nil {
					return nil, err
				}
			}
		default:
			_, width := utf8.DecodeRuneInString(input[pos:])
			if width <= 0 {
				width = 1
			}
			if mode == lexScript {
				end := pos + width
				if err := push(token{kind: tokRaw, raw: input[pos:end], span: Span{Start: pos, End: end}}); err != nil {
					return nil, err
				}
				pos = end
				continue
			}
			if tolerant {
				pos += width
				continue
			}
			hint := ""
			if input[pos] == '%' {
				hint = "unquoted % wildcard patterns are only valid directly after LIKE or ILIKE"
			}
			return nil, singleDiagError(
				DiagSyntax,
				"ERR_UNEXPECTED_CHAR",
				fmt.Sprintf("unexpected character %q", input[pos:pos+width]),
				Span{Start: pos, End: pos + width},
				hint,
			)
		}
	}

	tokens = append(tokens, token{kind: tokEOF, span: Span{Start: n, End: n}})
	return tokens, nil
}

func lexString(input string, quotePos, tokenStart int, allowBackslash, tolerant bool) (token, int, error) {
	n := len(input)
	pos := quotePos + 1
	var b strings.Builder
	for pos < n {
		ch := input[pos]
		if ch == 0 {
			if tolerant {
				pos++
				continue
			}
			return token{}, pos, singleDiagError(DiagSyntax, "ERR_NUL_BYTE", "string literal contains a NUL byte", Span{Start: pos, End: pos + 1}, "")
		}
		if allowBackslash && ch == '\\' {
			if pos+1 >= n {
				if tolerant {
					break
				}
				return token{}, pos, singleDiagError(DiagSyntax, "ERR_UNTERMINATED_STRING", "unterminated escape string literal", Span{Start: tokenStart, End: n}, "close string with '")
			}
			next := input[pos+1]
			switch next {
			case '\\':
				b.WriteByte('\\')
			case '\'':
				b.WriteByte('\'')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				if !tolerant {
					return token{}, pos, singleDiagError(
						DiagSyntax,
						"ERR_INVALID_ESCAPE",
						fmt.Sprintf("unsupported escape sequence '\\%c'", next),
						Span{Start: pos, End: pos + 2},
						`supported escapes in E'...' strings are \', \\, \n, \r, \t`,
					)
				}
				b.WriteByte(next)
			}
			pos += 2
			continue
		}
		if ch == '\'' {
			if pos+1 < n && input[pos+1] == '\'' {
				b.WriteByte('\'')
				pos += 2
				continue
			}
			pos++
			return token{
				kind: tokString,
				lit:  b.String(),
				raw:  input[tokenStart:pos],
				span: Span{Start: tokenStart, End: pos},
			}, pos, nil
		}
		b.WriteByte(ch)
		pos++
	}
	if tolerant {
		return token{
			kind: tokUnterminatedString,
			lit:  b.String(),
			raw:  input[tokenStart:n],
			span: Span{Start: tokenStart, End: n},
		}, n, nil
	}
	return token{}, n, singleDiagError(DiagSyntax, "ERR_UNTERMINATED_STRING", "unterminated string literal", Span{Start: tokenStart, End: n}, "close string with '")
}

func lexQuotedIdent(input string, start int, tolerant bool) (token, int, error) {
	n := len(input)
	pos := start + 1
	var b strings.Builder
	for pos < n {
		ch := input[pos]
		if ch == 0 {
			if tolerant {
				pos++
				continue
			}
			return token{}, pos, singleDiagError(DiagSyntax, "ERR_NUL_BYTE", "quoted identifier contains a NUL byte", Span{Start: pos, End: pos + 1}, "")
		}
		if ch == '"' {
			if pos+1 < n && input[pos+1] == '"' {
				b.WriteByte('"')
				pos += 2
				continue
			}
			pos++
			ident := b.String()
			if ident == "" && !tolerant {
				return token{}, pos, singleDiagError(DiagSyntax, "ERR_EMPTY_IDENTIFIER", "empty quoted identifier", Span{Start: start, End: pos}, "")
			}
			return token{
				kind: tokQuotedIdent,
				lit:  ident,
				raw:  input[start:pos],
				span: Span{Start: start, End: pos},
			}, pos, nil
		}
		b.WriteByte(ch)
		pos++
	}
	if tolerant {
		return token{
			kind: tokQuotedIdent,
			lit:  b.String(),
			raw:  input[start:n],
			span: Span{Start: start, End: n},
		}, n, nil
	}
	return token{}, n, singleDiagError(DiagSyntax, "ERR_UNTERMINATED_IDENT", "unterminated quoted identifier", Span{Start: start, End: n}, `close identifier with "`)
}

func isBareLikeDelimiter(input string, pos int) bool {
	ch := input[pos]
	switch ch {
	case ' ', '\t', '\n', '\r', '\f', '\v', ';', ',', '(', ')', '\'', '"', 0:
		return true
	case '-':
		return pos+1 < len(input) && input[pos+1] == '-'
	case '/':
		return pos+1 < len(input) && input[pos+1] == '*'
	default:
		return false
	}
}

func shouldLexBareLikePattern(input string, start int) bool {
	n := len(input)
	if start >= n || isBareLikeDelimiter(input, start) {
		return false
	}
	ch := input[start]
	// Preserve E'...' / e'...' escape string literals.
	if (ch == 'E' || ch == 'e') && start+1 < n && input[start+1] == '\'' {
		return false
	}
	if ch == '%' || ch == '\\' {
		return true
	}
	// Scan contiguous non-delimited run; trigger bare pattern only if it
	// contains '%' or '\' so column references (e.g. LIKE session_id),
	// function calls (LIKE LOWER(x)), and NULL lex as normal SQL tokens.
	for pos := start; pos < n; {
		if isBareLikeDelimiter(input, pos) {
			return false
		}
		if input[pos] == '%' || input[pos] == '\\' {
			return true
		}
		_, w := utf8.DecodeRuneInString(input[pos:])
		if w <= 0 {
			w = 1
		}
		pos += w
	}
	return false
}

func lexLikePattern(input string, start int, mode lexMode) (token, int, error) {
	n := len(input)
	pos := start
	for pos < n {
		if isBareLikeDelimiter(input, pos) {
			break
		}
		if input[pos] == '\\' {
			if pos+1 >= n {
				if mode == lexStrict {
					return token{}, pos, singleDiagError(
						DiagSyntax,
						"ERR_TRAILING_ESCAPE",
						"LIKE pattern ends with a dangling escape character",
						Span{Start: start, End: n},
						`escape a literal backslash as \\`,
					)
				}
				pos++
				break
			}
			next := input[pos+1]
			if next == 0 {
				if mode == lexStrict {
					return token{}, pos + 1, singleDiagError(
						DiagSyntax,
						"ERR_NUL_BYTE",
						"LIKE pattern contains a NUL byte",
						Span{Start: pos + 1, End: pos + 2},
						"",
					)
				}
				pos++
				break
			}
			if next == '\n' || next == '\r' {
				if mode == lexStrict {
					return token{}, pos, singleDiagError(
						DiagSyntax,
						"ERR_TRAILING_ESCAPE",
						"LIKE pattern ends with a dangling escape character before newline",
						Span{Start: pos, End: pos + 1},
						`escape a literal backslash as \\ or use a quoted pattern with ESCAPE '\'`,
					)
				}
				pos++
				break
			}
			_, w := utf8.DecodeRuneInString(input[pos+1:])
			if w <= 0 {
				w = 1
			}
			pos += 1 + w
			continue
		}
		_, w := utf8.DecodeRuneInString(input[pos:])
		if w <= 0 {
			w = 1
		}
		pos += w
	}
	raw := input[start:pos]
	return token{
		kind: tokLikePattern,
		lit:  raw,
		raw:  raw,
		span: Span{Start: start, End: pos},
	}, pos, nil
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isIdentContinue(b byte) bool {
	return isIdentStart(b) || isDigit(b)
}
