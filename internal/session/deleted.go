package session

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"slices"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/live"
)

// Deletions is local AX state, not part of a harness store or its index cache.
// Removing an entry restores that Session on the next scan. Never suppress a
// replacement store, changed transcript, ambiguous history or a live owner.
type Deletions map[string]string

func LoadDeletions() (Deletions, error) {
	d := Deletions{}
	err := axdir.ReadJSON(axdir.StatePath("deleted-sessions.json"), &d)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if d == nil {
		return nil, errors.New("invalid deleted Session records")
	}
	return d, nil
}

// Save publishes one whole batch under the AXQL confirmation ledger lock.
func (d Deletions) Save() error {
	return axdir.WriteJSON(axdir.StatePath("deleted-sessions.json"), d)
}

// DeletionGeneration deliberately ignores metadata and unrelated writes to
// a shared database. Database-backed records need a per-Session revision.
func DeletionGeneration(s Session) (string, error) {
	var stamp axdir.FileStamp
	file := s.File
	if cmp.Or(s.Format, s.Harness) == "opencode" {
		// File is a disposable search cache, not the native conversation.
		file = ""
	}
	if file != "" {
		var err error
		stamp, err = axdir.StatPath(file)
		if err != nil || !stamp.Valid || !stamp.IsReg {
			return "", errors.New("cannot verify saved transcript")
		}
	} else {
		if s.Database == "" || s.Last.IsZero() && s.TranscriptAt.IsZero() {
			return "", errors.New("missing saved Session revision")
		}
		db, err := axdir.StatPath(s.Database)
		if err != nil || !db.Valid || !db.IsReg {
			return "", errors.New("cannot verify saved database")
		}
		stamp.Dev, stamp.Ino = db.Dev, db.Ino
	}
	parts := []any{s.ID, s.Harness, s.Format, s.Store, file, s.Database, s.Created.UTC(), s.Last.UTC(), s.TranscriptAt.UTC(), stamp}
	if s.openCodeUpdated != 0 {
		parts = append(parts, s.openCodeUpdated)
	}
	data, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), nil
}

// VisibleRecords leaves caller-owned snapshots intact. A failed read must
// never make live work disappear. DELETE itself rejects unreadable state.
func VisibleRecords(rows []Session, active func(string) bool) []Session {
	if len(rows) == 0 {
		return rows
	}
	d, err := LoadDeletions()
	if err != nil {
		axlog.Printf("read deleted Session records: %v", err)
		return rows
	}
	if len(d) == 0 {
		return rows
	}
	// Keep every local collision visible to mutation guards. Otherwise a
	// second harness could reuse a hidden ID and replace its deletion record.
	counts := make(map[string]int)
	for i := range rows {
		s := &rows[i]
		if s.Host == "" && !s.NonAgent && d[s.ID] != "" {
			counts[s.ID]++
		}
	}
	var openCode map[string]bool
	hidden := func(s Session) bool {
		generation := d[s.ID]
		if generation == "" || s.Host != "" || s.NonAgent || s.ObservedOnly || s.LivePane != "" || s.Managed || s.ManagedRun != nil || s.ManagedRunID != "" || s.AmbiguousHistory || counts[s.ID] != 1 || active != nil && active(s.ID) {
			return false
		}
		if s.Isolated || cmp.Or(s.Format, s.Harness) == "opencode" {
			if openCode == nil {
				openCode = live.OpenCodeSessions()
			}
			if openCode[s.ID] {
				return false
			}
		}
		if e, ok := live.Lookup(s.ID); ok && live.Running(e) || live.LaunchPendingOrRunning(s.ID) {
			return false
		}
		current, err := DeletionGeneration(s)
		return err == nil && current == generation
	}
	first := slices.IndexFunc(rows, hidden)
	if first < 0 {
		return rows
	}
	out := make([]Session, first, len(rows)-1)
	copy(out, rows[:first])
	for _, s := range rows[first+1:] {
		if !hidden(s) {
			out = append(out, s)
		}
	}
	return out
}
