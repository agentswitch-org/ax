package service

import (
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
)

func TestIndexedOMPJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "renamed.jsonl")
	saved := session.Session{Details: session.Details{ID: "journal-id", Harness: "omp"}, Format: "omp", File: path}
	if got, ok := indexedOMPJournal([]session.Session{saved}, path); !ok || got.ID != saved.ID {
		t.Fatalf("renamed indexed history: %+v", got)
	}
	for name, change := range map[string]func(*session.Session){
		"remote":         func(s *session.Session) { s.Host = "remote" },
		"live pane":      func(s *session.Session) { s.LivePane = "other" },
		"task":           func(s *session.Session) { s.Subagent = true },
		"parent":         func(s *session.Session) { s.Parent = "parent" },
		"moved":          func(s *session.Session) { s.OMPMoved = true },
		"pi":             func(s *session.Session) { s.Format = "pi" },
		"foreign reader": func(s *session.Session) { s.Harness = "other" },
		"native":         func(s *session.Session) { s.ID = "pane-0123456789abcdef01234567" },
		"no ID":          func(s *session.Session) { s.ID = "" },
		"ID substring":   func(s *session.Session) { s.File = filepath.Join(filepath.Dir(path), s.ID+".jsonl") },
	} {
		t.Run(name, func(t *testing.T) {
			row := saved
			change(&row)
			if _, ok := indexedOMPJournal([]session.Session{row}, path); ok {
				t.Fatal("accepted unrelated history")
			}
		})
	}
	for _, other := range []session.Session{saved, {Details: session.Details{ID: "another"}, File: path}, {Details: saved.Details, File: path + ".old"}} {
		if _, ok := indexedOMPJournal([]session.Session{saved, other}, path); ok {
			t.Fatal("accepted ambiguous index")
		}
	}
}
