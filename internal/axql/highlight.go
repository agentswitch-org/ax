package axql

import (
	"strings"
	"unicode/utf8"
)

// HighlightKind classifies an AXQL source span for syntax highlighting.
type HighlightKind uint8

const (
	HighlightPlain HighlightKind = iota
	HighlightKeyword
	HighlightLiteral
	HighlightFunction
	HighlightEntity
	HighlightString
	HighlightNumber
	HighlightComment
	HighlightIdentifier
	HighlightOperator
	HighlightPunct
	HighlightInvalid
)

// HighlightSpan tags a non-overlapping byte range [Span.Start, Span.End) in
// source text with its syntax HighlightKind.
type HighlightSpan struct {
	Kind HighlightKind
	Span Span
}

// Highlight tokenizes input using the real AXQL tolerant lexer and built-in
// keyword/entity/function registries, returning sorted, non-overlapping UTF-8
// byte spans suitable for live syntax highlighting of incomplete, multiline,
// or wrapped editor buffers.
func Highlight(input string) []HighlightSpan {
	if input == "" {
		return nil
	}
	tokens, err := lexWithMode(input, 0, 0, lexTolerant)
	if err != nil {
		return nil
	}
	if len(tokens) > 0 && tokens[len(tokens)-1].kind == tokEOF {
		tokens = tokens[:len(tokens)-1]
	}

	spans := make([]HighlightSpan, 0, len(tokens)+4)
	prevEnd := 0
	for i, tok := range tokens {
		start := clampHighlightOffset(tok.span.Start, prevEnd, len(input))
		end := clampHighlightOffset(tok.span.End, start, len(input))
		if start > prevEnd {
			scanHighlightGap(input, prevEnd, start, &spans)
		}
		if end > start {
			var prev, next token
			if i > 0 {
				prev = tokens[i-1]
			}
			if i+1 < len(tokens) {
				next = tokens[i+1]
			}
			if kind := classifyHighlightToken(tok, prev, next); kind != HighlightPlain {
				spans = append(spans, HighlightSpan{
					Kind: kind,
					Span: Span{Start: start, End: end},
				})
			}
		}
		if end > prevEnd {
			prevEnd = end
		}
	}
	if prevEnd < len(input) {
		scanHighlightGap(input, prevEnd, len(input), &spans)
	}
	return spans
}

func clampHighlightOffset(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func classifyHighlightToken(tok, prev, next token) HighlightKind {
	switch tok.kind {
	case tokNull, tokTrue, tokFalse:
		return HighlightLiteral
	case tokString, tokUnterminatedString, tokLikePattern:
		return HighlightString
	case tokInt, tokFloat:
		return HighlightNumber
	case tokEq, tokNeq, tokLt, tokLte, tokGt, tokGte, tokPlus, tokMinus, tokStar, tokRaw:
		return HighlightOperator
	case tokComma, tokDot, tokLParen, tokRParen, tokSemi:
		return HighlightPunct
	case tokQuotedIdent:
		if isEntityPosition(prev.kind) {
			if _, ok := builtinRegistry.entities[canonicalIdent(tok.lit)]; ok {
				return HighlightEntity
			}
		}
		return HighlightIdentifier
	case tokIdent:
		if isContextualKeyword(tok, prev, next) {
			return HighlightKeyword
		}
		if prev.kind != tokDot && next.kind == tokLParen {
			if allowedFunctions[strings.ToLower(tok.lit)] {
				return HighlightFunction
			}
		}
		if isEntityPosition(prev.kind) {
			if _, ok := builtinRegistry.entities[canonicalIdent(tok.lit)]; ok {
				return HighlightEntity
			}
		}
		return HighlightPlain
	default:
		if tok.kind.isReservedKeyword() {
			return HighlightKeyword
		}
		return HighlightPlain
	}
}

func isEntityPosition(prevKind tokenKind) bool {
	return prevKind == tokFrom || prevKind == tokJoin || prevKind == tokUpdate
}

func isContextualKeyword(tok, prev, next token) bool {
	if prev.kind == tokDot || prev.kind == tokAs {
		return false
	}
	switch strings.ToUpper(tok.lit) {
	case "WITH", "RECURSIVE", "UNION", "ALL", "EXCEPT", "INTERSECT", "CASE", "WHEN", "THEN", "ELSE", "END", "FILTER", "EXISTS", "COLLATE", "CROSS", "RIGHT", "FULL", "USING":
		return true
	case "GROUP":
		return next.kind == tokBy
	case "LOCATION":
		return prev.kind == tokCreate
	case "ON":
		return next.kind != tokLParen
	case "ASC", "DESC":
		return next.kind != tokLParen
	case "NULLS":
		return next.kind == tokIdent && (strings.EqualFold(next.lit, "FIRST") || strings.EqualFold(next.lit, "LAST"))
	case "FIRST", "LAST":
		return prev.kind == tokIdent && strings.EqualFold(prev.lit, "NULLS")
	default:
		return false
	}
}

// scanHighlightGap inspects bytes skipped by lexWithMode(lexTolerant) between
// real tokens so comments (-- ... and /* ... */, including unterminated block
// comments at EOF) and unexpected stray characters are classified without
// duplicating string/literal lexing.
func scanHighlightGap(input string, start, end int, out *[]HighlightSpan) {
	pos := start
	for pos < end {
		ch := input[pos]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v' {
			pos++
			continue
		}
		if ch == '-' && pos+1 < end && input[pos+1] == '-' {
			cStart := pos
			pos += 2
			for pos < end && input[pos] != '\n' {
				pos++
			}
			*out = append(*out, HighlightSpan{
				Kind: HighlightComment,
				Span: Span{Start: cStart, End: pos},
			})
			continue
		}
		if ch == '/' && pos+1 < end && input[pos+1] == '*' {
			cStart := pos
			pos += 2
			closed := false
			for pos+1 < end {
				if input[pos] == '*' && input[pos+1] == '/' {
					pos += 2
					closed = true
					break
				}
				pos++
			}
			if !closed {
				pos = end
			}
			*out = append(*out, HighlightSpan{
				Kind: HighlightComment,
				Span: Span{Start: cStart, End: pos},
			})
			continue
		}
		badStart := pos
		for pos < end {
			b := input[pos]
			if b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f' || b == '\v' {
				break
			}
			if (b == '-' && pos+1 < end && input[pos+1] == '-') || (b == '/' && pos+1 < end && input[pos+1] == '*') {
				break
			}
			_, w := utf8.DecodeRuneInString(input[pos:end])
			if w <= 0 {
				w = 1
			}
			pos += w
		}
		if pos > badStart {
			*out = append(*out, HighlightSpan{
				Kind: HighlightInvalid,
				Span: Span{Start: badStart, End: pos},
			})
		}
	}
}
