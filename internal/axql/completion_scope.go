package axql

import "strings"

// CompletionScope summarizes the active statement surrounding a completion
// cursor for authorization and capability gating. It reuses
// activeStatementBounds, the tolerant AXQL lexer, scanCompletionQueryInfo, and
// builtinRegistry so completion scope never diverges from the completion engine.
type CompletionScope struct {
	// StatementKind is StmtSelect, StmtUpdate, StmtCreate, or "" when the
	// leading statement keyword is absent or still being edited at the cursor.
	StatementKind StatementKind

	// HasTranscriptRef reports whether the active statement references any
	// transcript-backed relation in builtinRegistry via FROM, JOIN, UPDATE, or
	// qualified field access.
	HasTranscriptRef bool

	// HasSetLocation reports whether an UPDATE statement has a completed SET
	// assignment targeting sessions.location.
	HasSetLocation bool

	// HasSetMetadata reports whether an UPDATE statement has a completed SET
	// assignment targeting a non-location updatable session field.
	HasSetMetadata bool
}

// IsTranscriptEntity reports whether name refers to a transcript-backed AXQL
// relation according to builtinRegistry.
func IsTranscriptEntity(name string) bool {
	es := builtinRegistry.entities[canonicalIdent(name)]
	return es != nil && es.requiresTranscript
}

// isTokenEditedAtCursor reports whether cursorInSeg is actively editing tok.
// A closed double-quoted identifier with the cursor immediately after its
// closing quote is already complete (matching completeSingleStatement).
func isTokenEditedAtCursor(tok token, cursorInSeg int) bool {
	if cursorInSeg <= tok.span.Start || cursorInSeg > tok.span.End {
		return false
	}
	if tok.kind == tokQuotedIdent && cursorInSeg == tok.span.End && isClosedQuotedIdent(tok.raw) {
		return false
	}
	return true
}

// InspectCompletionScope inspects the active AXQL statement containing
// cursorByte using activeStatementBounds, tolerant lexing,
// scanCompletionQueryInfo, and builtinRegistry.
func InspectCompletionScope(input string, cursorByte int) CompletionScope {
	pos := clampUTF8Offset(input, cursorByte)
	segStart, segEnd := activeStatementBounds(input, pos)
	seg := input[segStart:segEnd]
	cursorInSeg := pos - segStart

	tokens, _ := lexWithMode(seg, 0, 0, lexTolerant)
	if len(tokens) > 0 && tokens[len(tokens)-1].kind == tokEOF {
		tokens = tokens[:len(tokens)-1]
	}
	if len(tokens) == 0 {
		return CompletionScope{}
	}

	info := scanCompletionQueryInfo(tokens)
	var out CompletionScope

	// Any FROM, JOIN, or UPDATE source marked requiresTranscript in the schema registry.
	for _, src := range info.sources {
		if src.entity != nil && src.entity.requiresTranscript {
			out.HasTranscriptRef = true
			break
		}
	}
	// Qualified access (<qualifier>.) before FROM/JOIN or via resolved table/alias.
	if !out.HasTranscriptRef {
		for i := 0; i+1 < len(tokens); i++ {
			if (tokens[i].kind == tokIdent || tokens[i].kind == tokQuotedIdent) && tokens[i+1].kind == tokDot {
				if es := info.resolveQualifier(canonicalIdent(tokens[i].lit)); es != nil && es.requiresTranscript {
					out.HasTranscriptRef = true
					break
				}
			}
		}
	}

	// Statement kind is established only once the leading keyword precedes cursor.
	if tokens[0].span.End >= cursorInSeg {
		return out
	}
	out.StatementKind = info.stmtKind
	if out.StatementKind != StmtUpdate {
		return out
	}

	target := info.entity
	if target == nil {
		target = builtinRegistry.entities[EntitySessions]
	}

	// Inspect completed top-level UPDATE ... SET assignments against target's updatable fields.
	inSet := false
	expectField := false
	parenDepth := 0
	for i := 1; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.kind == tokLParen {
			parenDepth++
			continue
		}
		if tok.kind == tokRParen {
			if parenDepth > 0 {
				parenDepth--
			}
			continue
		}
		if parenDepth > 0 {
			continue
		}
		if !inSet {
			if tok.kind == tokSet && !isTokenEditedAtCursor(tok, cursorInSeg) {
				inSet = true
				expectField = true
			}
			continue
		}
		if tok.kind == tokWhere || tok.kind == tokOrder || tok.kind == tokLimit || tok.kind == tokOffset ||
			(tok.kind == tokIdent && strings.EqualFold(tok.lit, "ON")) {
			break
		}
		if expectField {
			if tok.kind == tokIdent || tok.kind == tokQuotedIdent {
				if !isTokenEditedAtCursor(tok, cursorInSeg) {
					field := canonicalIdent(tok.lit)
					if field == SessionFieldLocation {
						out.HasSetLocation = true
					} else if target != nil {
						if idx, ok := target.fieldIndex[field]; ok && target.spec.Fields[idx].Updatable {
							out.HasSetMetadata = true
						}
					}
				}
				expectField = false
			}
			continue
		}
		if tok.kind == tokComma {
			expectField = true
		}
	}
	return out
}
