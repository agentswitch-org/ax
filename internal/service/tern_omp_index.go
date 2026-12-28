package service

import (
	"cmp"
	"path/filepath"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/session"
)

// Match the literal path, not a filename UUID, path suffix or directory.
// Even an exact match cannot disambiguate duplicate local Session keys.
func indexedOMPJournal(rows []session.Session, reported string) (session.Session, bool) {
	if !filepath.IsAbs(reported) || filepath.Clean(reported) != reported || filepath.Ext(reported) != ".jsonl" {
		return session.Session{}, false
	}
	var saved *session.Session
	for i := range rows {
		row := &rows[i]
		if row.Host != "" || row.File != reported {
			continue
		}
		if saved != nil || cmp.Or(row.Format, row.Harness) != "omp" || row.Harness != "omp" || row.Database != "" ||
			row.Managed || row.Subagent || row.Parent != "" || row.OMPMoved || row.NonAgent || row.LivePane != "" ||
			adopt.IsNativeID(row.ID) || axdir.ValidateSessionID(row.ID) != nil {
			return session.Session{}, false
		}
		saved = row
	}
	if saved == nil {
		return session.Session{}, false
	}
	for i := range rows {
		if &rows[i] != saved && rows[i].Host == "" && rows[i].ID == saved.ID {
			return session.Session{}, false
		}
	}
	return *saved, true
}
