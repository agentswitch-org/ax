package axql

import (
	"strings"
	"testing"
)

func TestIsTranscriptEntityMatchesRegistry(t *testing.T) {
	for name, es := range builtinRegistry.entities {
		if got := IsTranscriptEntity(name); got != es.requiresTranscript {
			t.Errorf("IsTranscriptEntity(%q) = %v, want %v", name, got, es.requiresTranscript)
		}
		if got := IsTranscriptEntity(strings.ToUpper(name)); got != es.requiresTranscript {
			t.Errorf("IsTranscriptEntity(%q) = %v, want %v", strings.ToUpper(name), got, es.requiresTranscript)
		}
	}
	for _, unknown := range []string{"", "unknown_entity", "session"} {
		if IsTranscriptEntity(unknown) {
			t.Errorf("IsTranscriptEntity(%q) = true, want false", unknown)
		}
	}
}

func TestInspectCompletionScope(t *testing.T) {
	cases := []struct {
		name            string
		query           string
		cursor          int // -1 means end of query
		wantStmt        StatementKind
		wantHasTrans    bool
		wantSetLocation bool
		wantSetMetadata bool
	}{
		{
			name:   "empty",
			query:  "",
			cursor: 0,
		},
		{
			name:   "editing leading keyword",
			query:  "SELECT",
			cursor: 6,
		},
		{
			name:   "cursor in middle of leading keyword",
			query:  "SELECT * FROM sessions",
			cursor: 3,
		},
		{
			name:         "cursor before leading keyword still detects transcript ref",
			query:        "SELECT * FROM messages",
			cursor:       0,
			wantHasTrans: true,
		},
		{
			name:         "select from session_activity",
			query:        "SELECT * FROM session_activity WHERE ",
			cursor:       -1,
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:         "quoted identifier mixed case",
			query:        `SELECT * FROM "Session_Activity" WHERE `,
			cursor:       -1,
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:         "qualified reference before FROM",
			query:        "SELECT session_activity.last",
			cursor:       -1,
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:         "quoted qualified reference before FROM",
			query:        `SELECT "messages".con`,
			cursor:       -1,
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:         "cursor in middle before LEFT JOIN session_activity",
			query:        "SELECT a.last FROM sessions s LEFT JOIN session_activity a ON s.id = a.id",
			cursor:       len("SELECT a.last"),
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:         "cursor in middle before JOIN messages",
			query:        "SELECT m.content FROM sessions s INNER JOIN messages m ON s.id = m.session_id",
			cursor:       len("SELECT m.content"),
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:     "non-transcript JOIN preserves select scope",
			query:    "SELECT * FROM sessions s JOIN locations l ",
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:     "session_locations is not transcript",
			query:    "SELECT * FROM session_locations WHERE ",
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:     "string literals and escape strings do not trigger transcript or split",
			query:    `SELECT 'FROM messages; JOIN session_activity', E'it\'s session_activity.last' FROM sessions WHERE name = 'messages.content' `,
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:     "line and block comments do not trigger transcript or split",
			query:    "-- FROM messages;\nSELECT /* JOIN session_activity */ * FROM sessions WHERE ",
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:     "unterminated block comment ignored safely",
			query:    "SELECT * FROM sessions /* FROM messages JOIN session_activity",
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:     "semicolon isolates later statement from earlier transcript query",
			query:    "SELECT * FROM messages; SELECT * FROM ",
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:         "cursor inside first statement sees transcript while second does not",
			query:        "SELECT * FROM messages WHERE ; SELECT * FROM sessions",
			cursor:       len("SELECT * FROM messages WHERE "),
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:     "cursor inside second statement isolated from first transcript",
			query:    "SELECT * FROM session_activity; SELECT id FROM locations WHERE ",
			cursor:   -1,
			wantStmt: StmtSelect,
		},
		{
			name:         "cursor right after terminating semicolon preserves preceding statement",
			query:        "SELECT * FROM messages;",
			cursor:       len("SELECT * FROM messages;"),
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:   "semicolon followed by space starts fresh empty statement",
			query:  "SELECT * FROM messages; ",
			cursor: len("SELECT * FROM messages; "),
		},
		{
			name:         "multibyte UTF-8 before transcript join",
			query:        "SELECT 'café 界', a.last FROM sessions s LEFT JOIN session_activity a ON s.id = a.id",
			cursor:       len("SELECT 'café 界', a.last"),
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:     "create location statement",
			query:    "CREATE LOCATION 'ws' ",
			cursor:   -1,
			wantStmt: StmtCreate,
		},
		{
			name:            "update set location completed",
			query:           "UPDATE sessions SET location = 'ws' ",
			cursor:          -1,
			wantStmt:        StmtUpdate,
			wantSetLocation: true,
		},
		{
			name:            "update set quoted location completed without trailing space",
			query:           `UPDATE sessions SET "location"`,
			cursor:          -1,
			wantStmt:        StmtUpdate,
			wantSetLocation: true,
		},
		{
			name:     "update set partial unquoted location at cursor ignored",
			query:    "UPDATE sessions SET loc",
			cursor:   -1,
			wantStmt: StmtUpdate,
		},
		{
			name:     "update set cursor in middle of location ignored",
			query:    "UPDATE sessions SET location = 'ws'",
			cursor:   len("UPDATE sessions SET loc"),
			wantStmt: StmtUpdate,
		},
		{
			name:            "update set cursor in middle of name still detects later location",
			query:           "UPDATE sessions SET name = 'a', location = 'ws'",
			cursor:          len("UPDATE sessions SET na"),
			wantStmt:        StmtUpdate,
			wantSetLocation: true,
		},
		{
			name:            "update set cursor in middle of location still detects earlier name",
			query:           "UPDATE sessions SET name = 'a', location = 'ws'",
			cursor:          len("UPDATE sessions SET name = 'a', loc"),
			wantStmt:        StmtUpdate,
			wantSetMetadata: true,
		},
		{
			name:            "update set metadata ignores location in WHERE and function parens and comments",
			query:           "UPDATE sessions SET name = COALESCE(name, 'x'), group = 'g' /* , location = 'ws' */ WHERE location = 'work' ",
			cursor:          -1,
			wantStmt:        StmtUpdate,
			wantSetMetadata: true,
		},
		{
			name:            "update set quoted keyword field name does not end SET clause",
			query:           `UPDATE sessions SET "WHERE" = 'x', "location" = 'ws' `,
			cursor:          -1,
			wantStmt:        StmtUpdate,
			wantSetLocation: true,
		},
		{
			name:            "update set group field is detected as metadata",
			query:           "UPDATE sessions SET group = 'g' ",
			cursor:          -1,
			wantStmt:        StmtUpdate,
			wantSetMetadata: true,
		},
		{
			name:            "update set string literal with comma and WHERE does not spoof location",
			query:           "UPDATE sessions SET name = 'a, location = b WHERE c' ",
			cursor:          -1,
			wantStmt:        StmtUpdate,
			wantSetMetadata: true,
		},
		{
			name:         "quoted transcript join with quoted space alias detected",
			query:        `SELECT * FROM sessions s JOIN "session_activity" AS "act table" ON s.id = `,
			cursor:       -1,
			wantStmt:     StmtSelect,
			wantHasTrans: true,
		},
		{
			name:     "update set unterminated quoted ident ending in escaped quote ignored",
			query:    `UPDATE sessions SET "location""`,
			cursor:   -1,
			wantStmt: StmtUpdate,
		},
		{
			name:            "update set cursor before SET still detects completed SET location",
			query:           "UPDATE sessions SET location = 'ws'",
			cursor:          len("UPDATE sess"),
			wantStmt:        StmtUpdate,
			wantSetLocation: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cursor := tc.cursor
			if cursor < 0 {
				cursor = len(tc.query)
			}
			got := InspectCompletionScope(tc.query, cursor)
			if got.StatementKind != tc.wantStmt {
				t.Errorf("StatementKind = %q, want %q", got.StatementKind, tc.wantStmt)
			}
			if got.HasTranscriptRef != tc.wantHasTrans {
				t.Errorf("HasTranscriptRef = %v, want %v", got.HasTranscriptRef, tc.wantHasTrans)
			}
			if got.HasSetLocation != tc.wantSetLocation {
				t.Errorf("HasSetLocation = %v, want %v", got.HasSetLocation, tc.wantSetLocation)
			}
			if got.HasSetMetadata != tc.wantSetMetadata {
				t.Errorf("HasSetMetadata = %v, want %v", got.HasSetMetadata, tc.wantSetMetadata)
			}
		})
	}
}

func TestInspectCompletionScopeMidUTF8AndOutOfBounds(t *testing.T) {
	q := "SELECT 'é' FROM session_activity WHERE "
	idx := strings.Index(q, "é") + 1
	got := InspectCompletionScope(q, idx)
	if got.StatementKind != StmtSelect || !got.HasTranscriptRef {
		t.Fatalf("mid-UTF8 InspectCompletionScope = %+v", got)
	}
	if gotNeg := InspectCompletionScope(q, -5); gotNeg.StatementKind != "" || !gotNeg.HasTranscriptRef {
		t.Fatalf("negative cursor InspectCompletionScope = %+v", gotNeg)
	}
	if gotPast := InspectCompletionScope(q, len(q)+50); gotPast.StatementKind != StmtSelect || !gotPast.HasTranscriptRef {
		t.Fatalf("past-end cursor InspectCompletionScope = %+v", gotPast)
	}
}
