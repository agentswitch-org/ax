package finder

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/queryfile"
)

const (
	axqlDraftSchemaVersion = 1
	axqlDraftFilename      = "axql-draft.json"
	axqlDraftLockFilename  = "axql-draft.lock"
	axqlDraftMaxFileBytes  = 64 << 10
)

type axqlDraftState struct {
	Version   int    `json:"version"`
	Query     string `json:"query"`
	Cursor    int    `json:"cursor,omitempty"`
	SavedName string `json:"saved_name,omitempty"`
	SQLite    bool   `json:"sqlite_like,omitempty"`
	Revision  uint64 `json:"revision"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
}

func axqlDraftPath() string {
	return axdir.StatePath(axqlDraftFilename)
}

func axqlDraftLockPath() string {
	return axdir.StatePath(axqlDraftLockFilename)
}

// checkAXQLDraftSafePath refuses symlinks and non-regular/non-dir targets on
// the private state directory, draft file, and lock file.
func checkAXQLDraftSafePath(dir, file, lock string) error {
	if fi, err := os.Lstat(dir); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("unsafe AXQL draft state directory %q", dir)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, p := range []string{file, lock} {
		if p == "" {
			continue
		}
		if fi, err := os.Lstat(p); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				return fmt.Errorf("unsafe AXQL draft file %q", p)
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

var errMalformedDraft = errors.New("malformed AXQL draft")

func parseAXQLDraftBytes(data []byte) (axqlDraftState, bool, error) {
	if len(data) == 0 || len(data) > axqlDraftMaxFileBytes || !utf8.Valid(data) {
		return axqlDraftState{}, false, errors.New("malformed AXQL draft file")
	}
	var st axqlDraftState
	if err := json.Unmarshal(data, &st); err != nil {
		return axqlDraftState{}, false, err
	}
	if st.Version != axqlDraftSchemaVersion {
		return axqlDraftState{}, false, fmt.Errorf("unsupported AXQL draft version %d", st.Version)
	}
	clean := sanitizeAXQLQueryText(st.Query)
	maxBytes := axql.DefaultLimits().MaxQueryBytes
	if maxBytes <= 0 {
		maxBytes = 8192
	}
	if len(clean) > maxBytes {
		return axqlDraftState{}, false, fmt.Errorf("AXQL draft exceeds %d byte limit", maxBytes)
	}
	st.Query = clean
	st.Cursor = clampByteCursor(st.Query, st.Cursor)
	name := sanitizeAXQLDisplay(strings.TrimSpace(st.SavedName))
	if name != "" {
		if _, err := queryfile.Path(name); err != nil {
			name = ""
		}
	}
	st.SavedName = name
	return st, true, nil
}

func loadAXQLDraftFileAt(dir, path, lock string) (axqlDraftState, bool, error) {
	if err := checkAXQLDraftSafePath(dir, path, lock); err != nil {
		return axqlDraftState{}, false, err
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return axqlDraftState{}, false, nil
		}
		return axqlDraftState{}, false, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return axqlDraftState{}, false, errors.New("AXQL draft is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, axqlDraftMaxFileBytes+1))
	if err != nil {
		return axqlDraftState{}, false, err
	}
	st, ok, err := parseAXQLDraftBytes(data)
	if err != nil {
		return axqlDraftState{}, false, fmt.Errorf("%w: %v", errMalformedDraft, err)
	}
	return st, ok, nil
}

func loadAXQLDraftFile() (axqlDraftState, bool, error) {
	path := axqlDraftPath()
	return loadAXQLDraftFileAt(filepath.Dir(path), path, axqlDraftLockPath())
}

func saveAXQLDraftFile(draft axqlDraftState, baseRev uint64) (nextRev uint64, written bool, err error) {
	path := axqlDraftPath()
	dir := filepath.Dir(path)
	lock := axqlDraftLockPath()
	if err := checkAXQLDraftSafePath(dir, path, lock); err != nil {
		return 0, false, err
	}
	// Creating a draft must not change permissions on an existing state directory.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, false, err
	}
	if err := checkAXQLDraftSafePath(dir, path, lock); err != nil {
		return 0, false, err
	}
	err = axdir.WithLock(lock, func() error {
		if err := checkAXQLDraftSafePath(dir, path, lock); err != nil {
			return err
		}
		cur, exists, readErr := loadAXQLDraftFileAt(dir, path, lock)
		if readErr != nil && !errors.Is(readErr, errMalformedDraft) {
			return readErr
		}
		if draft.UpdatedAt == 0 {
			// Cursor-only updates apply to the same worksheet revision only.
			if !exists || cur.Revision != baseRev || cur.Cursor == draft.Cursor {
				return nil
			}
			cur.Cursor = draft.Cursor
			draft = cur
		} else if exists && cur.Revision > baseRev && cur.UpdatedAt >= draft.UpdatedAt {
			return nil
		}
		nextRev = max(cur.Revision, baseRev) + 1
		draft.Version = axqlDraftSchemaVersion
		draft.Revision = nextRev
		draft.Query = sanitizeAXQLQueryText(draft.Query)
		maxBytes := axql.DefaultLimits().MaxQueryBytes
		if maxBytes <= 0 {
			maxBytes = 8192
		}
		if len(draft.Query) > maxBytes {
			return fmt.Errorf("AXQL draft exceeds %d byte limit", maxBytes)
		}
		draft.Cursor = clampByteCursor(draft.Query, draft.Cursor)
		data, err := json.Marshal(draft)
		if err != nil {
			return err
		}
		if err := axdir.WriteFileAtomic(path, data, 0o600); err != nil {
			return err
		}
		written = true
		return nil
	})
	return nextRev, written, err
}

func (p *picker) ensureAXQLDraftLoaded() {
	if p.axqlDraftLoaded {
		return
	}
	p.axqlDraftLoaded = true
	st, ok, err := loadAXQLDraftFile()
	if err != nil {
		p.notice = "Cannot read AXQL draft; opening an empty worksheet"
		return
	}
	if !ok {
		return
	}
	p.axqlDraftBaseRev = st.Revision
	// Do not clobber a draft already populated in memory (for example in unit
	// tests or after an active filter seeded the buffer).
	if p.axql.initialized || p.axqlLastQuery != "" {
		return
	}
	p.axqlLastQuery = st.Query
	p.axql.reviewLike = !st.SQLite && config.CheckStoredAXQL(st.Query) != nil
	p.axqlLastCursor = st.Cursor
	p.axqlLastCursorText = st.Query
	p.axqlHasCursor = true
	p.axqlLastSaved = st.SavedName
}

func nextAXQLEditTime(previous int64) int64 {
	return max(time.Now().UnixNano(), previous+1)
}

func (p *picker) persistAXQLDraft() {
	if !p.axqlDraftDirty || p.axql.nvim != nil {
		return
	}
	query := p.axqlLastQuery
	cursor := p.axqlLastCursor
	saved := p.axqlLastSaved
	if p.axql.initialized {
		query = p.axql.ed.text
		cursor = p.axql.ed.savedInsertCursor()
		saved = p.axql.savedName
	}
	nextRev, written, err := saveAXQLDraftFile(axqlDraftState{
		Version:   axqlDraftSchemaVersion,
		Query:     query,
		Cursor:    clampByteCursor(query, cursor),
		SavedName: saved,
		SQLite:    !p.axql.reviewLike,
		UpdatedAt: p.axqlDraftEditedAt,
	}, p.axqlDraftBaseRev)
	if err != nil {
		p.notice = "Cannot save AXQL draft; changes are only in this picker"
		return
	}
	if written {
		p.axqlDraftBaseRev = nextRev
	}
	p.axqlDraftDirty = false
	p.axqlDraftEditedAt = 0
}
