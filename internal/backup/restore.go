package backup

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

// Pin a single physical store (including its child globs) before resolving
// collisions. An ID in another store may be skipped or forked, never removed.
func destinationStore(h config.Harness, label string) (config.Harness, error) {
	var selected []config.Store
	var root string
	for _, st := range h.EffectiveStores() {
		if st.Xlate != "" || st.Label != label {
			continue
		}
		dir, ok := config.StoreRoot(h.Format, st)
		if !ok {
			continue
		}
		if st.DB != "" {
			dir = st.DB
		}
		if root == "" {
			root = dir
		}
		if dir == root {
			selected = append(selected, st)
		}
	}
	if len(selected) == 0 {
		return h, fmt.Errorf("no local destination store %q for %s", label, h.Name)
	}
	if h.Format == "antigravity" && filepath.Base(selected[0].DB) != "conversation_summaries.db" {
		return h, fmt.Errorf("unsupported Antigravity summary database %q", selected[0].DB)
	}
	h.Stores = selected
	return h, nil
}

func ownsSession(h config.Harness, s session.Session) bool {
	if s.Store != h.Stores[0].Label {
		return false
	}
	if db := h.Stores[0].DB; db != "" {
		return s.Database != "" && filepath.Clean(db) == filepath.Clean(s.Database)
	}
	_, ok := h.TranscriptStore(s.File)
	return ok
}

func stagedHarness(h config.Harness, root, stage string) config.Harness {
	st := h.Stores[0]
	if st.DB != "" {
		st.DB = filepath.Join(stage, filepath.Base(st.DB))
	} else {
		abs, _ := filepath.Abs(st.Glob)
		rel, _ := filepath.Rel(root, abs)
		st.Glob = filepath.Join(stage, rel)
	}
	h.Stores = []config.Store{st}
	return h
}

// Run the real encoder even for a dry-run. Only publish staged files after the
// destination transaction has accepted all rows. Keep originals until commit.
func restoreBuiltin(h config.Harness, rec SessionRecord, owner *session.Session, opts ImportOptions, res *ImportResult) (err error) {
	root, err := harnessStoreRoot(h.Format, h)
	if err != nil {
		return err
	}
	if h.Format == "opencode" {
		root = filepath.Dir(root)
	}
	stageParent := ""
	if !opts.DryRun {
		if err := os.MkdirAll(root, 0700); err != nil {
			return err
		}
		stageParent = root
	}
	stage, err := os.MkdirTemp(stageParent, ".ax-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	tmpH := stagedHarness(h, root, stage)
	id := res.RestoredID
	var path string
	if res.UsedNative {
		if h.Format != "opencode" {
			path, err = restoreNative(h.Format, tmpH, rec, id, res.Dir)
			if err != nil {
				return err
			}
			if h.Format != "antigravity" {
				file := path
				if h.Format == "grok" {
					file = filepath.Join(filepath.Dir(file), "updates.jsonl")
				}
				staged := session.Session{Details: session.Details{ID: id, Dir: res.Dir}, File: file, Format: h.Format}
				parsed, err := convert.LoadForBackup(h.Format, staged)
				if err != nil {
					return fmt.Errorf("invalid native transcript: %w", err)
				}
				if len(parsed.Messages) == 0 && (owner != nil || len(rec.Messages) > 0) {
					return fmt.Errorf("replacement has no readable messages")
				}
			}
		}
	} else {
		conv := toConvertConversation(rec, res.Dir)
		sanitizeCanonicalForWrite(&conv)
		wr, err := convert.WriteWithID(conv, tmpH, id, opts.AllowLoss)
		res.Losses, res.Messages = wr.Losses, wr.Messages
		if err != nil {
			return fmt.Errorf("canonical restore to %s: %w", h.Name, err)
		}
		path = wr.Path
		if tmpH.Stores[0].DB != "" {
			s := session.Session{Details: session.Details{ID: id}, Database: tmpH.Stores[0].DB, Isolated: true}
			rec.Native, err = captureNative(h.Format, s)
			if err != nil {
				return err
			}
		}
	}
	if path != "" {
		rel, err := filepath.Rel(stage, path)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("unexpected staging path %q", path)
		}
		res.Path = filepath.Join(root, rel)
	}
	if h.Format == "opencode" {
		res.Path = h.Stores[0].DB
	}
	files, err := planFiles(h, rec, owner, opts.parent, res, stage, root)
	if err != nil {
		return err
	}
	if opts.samePathOnly && (len(files) != 1 || !files[0].replace || files[0].src == "") {
		return fmt.Errorf("cannot atomically move an existing OMP journal on macOS; use --on-conflict fork")
	}
	// A supervisor retains its claim even when it has no discoverable
	// route. Take it before touching the destination, and release it only
	// after both the file recovery and database rollback defers have run.
	if owner != nil {
		release, err := live.Claim(id)
		if errors.Is(err, axdir.ErrLocked) {
			return fmt.Errorf("cannot overwrite active Session %s: %w", id, err)
		}
		if err != nil {
			return err
		}
		defer release()
	}
	var tx *sql.Tx
	if dest := h.Stores[0].DB; dest != "" {
		if opts.DryRun {
			if _, err := os.Stat(dest); os.IsNotExist(err) {
				dest = filepath.Join(stage, "preflight.db")
			} else if err != nil {
				return err
			}
		}
		if f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600); err == nil {
			if err := f.Close(); err != nil {
				return err
			}
		} else if !os.IsExist(err) {
			return err
		}
		db, err := openSQLite(dest, "rw")
		if err != nil {
			return err
		}
		defer db.Close()
		tx, err = db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		merge := mergeOpenCode
		if h.Format == "antigravity" {
			merge = mergeAntigravity
		}
		if err := merge(tx, rec, id, res.Dir, owner != nil); err != nil {
			return err
		}
	}
	if opts.DryRun {
		return nil
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	var journal *journalPin
	if owner != nil {
		journal, err = opts.guard.check(h, owner, true)
		if err != nil {
			return err
		}
		if journal != nil {
			defer journal.Close()
			if journal.publish != nil {
				return journal.publish(r, files[0], journal.File, opts.journal, rec, res)
			}
		}
	}
	var applied []fileChange
	defer func() {
		for i := len(applied) - 1; i >= 0; i-- {
			f := applied[i]
			if err == nil {
				if f.saved != "" {
					_ = r.Remove(f.saved)
				}
				continue
			}
			if f.saved != "" {
				if e := r.Rename(f.saved, f.dest); e != nil {
					err = errors.Join(err, fmt.Errorf("recover original from %s: %w", f.saved, e))
				}
			} else if f.src != "" {
				err = errors.Join(err, r.Remove(f.dest))
			}
		}
	}()
	for _, f := range files {
		if err := r.MkdirAll(filepath.Dir(f.dest), 0700); err != nil {
			return err
		}
		if f.replace {
			f.saved = f.dest + ".ax-old-" + NewBackupID()
			if err := r.Link(f.dest, f.saved); err != nil {
				return err
			}
			if journal != nil {
				pinned, err := journal.Stat()
				saved, statErr := r.Lstat(f.saved)
				if err != nil || statErr != nil || !os.SameFile(pinned, saved) || !sameJournal(opts.journal, saved) {
					return errors.Join(fmt.Errorf("OMP journal changed before replacing Session %s", id), r.Remove(f.saved))
				}
			}
			applied = append(applied, f)
			if f.src == "" {
				err = r.Remove(f.dest)
			} else {
				err = r.Rename(f.src, f.dest)
			}
			if err != nil {
				return err
			}
		} else {
			if err := r.Link(f.src, f.dest); err != nil {
				return err
			}
			applied = append(applied, f)
		}
	}
	metaPath := axdir.StatePath("meta", id+".json")
	old, readErr := os.ReadFile(metaPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	if err := saveRestoredMeta(id, rec); err != nil {
		return err
	}
	if tx != nil {
		if err := tx.Commit(); err != nil {
			if os.IsNotExist(readErr) {
				return errors.Join(err, os.Remove(metaPath))
			}
			return errors.Join(err, axdir.WriteFileAtomic(metaPath, old, 0600))
		}
	}
	return nil
}

type fileChange struct {
	src, dest, saved string
	replace          bool
}

func planFiles(h config.Harness, rec SessionRecord, owner *session.Session, parent *ImportResult, res *ImportResult, stage, root string) ([]fileChange, error) {
	if h.Format == "opencode" {
		return nil, nil
	}
	var files []fileChange
	add := func(src, dest string, replace bool) error {
		rel, err := filepath.Rel(root, dest)
		if err != nil || !filepath.IsLocal(rel) {
			return fmt.Errorf("destination outside store: %s", dest)
		}
		info, err := os.Lstat(dest)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && (!replace || !info.Mode().IsRegular()) {
			return fmt.Errorf("unowned destination %s", dest)
		}
		if err != nil && src == "" {
			return nil
		}
		files = append(files, fileChange{src: src, dest: rel, replace: err == nil})
		return nil
	}
	if parent != nil {
		if err := stageChild(h, rec, parent, res, root, stage); err != nil {
			return nil, err
		}
	}
	if h.Format == "antigravity" {
		// The steps DB and either transcript can be authoritative. Retire
		// missing variants through the same rollback log as replacements.
		db := filepath.Join("conversations", res.RestoredID+".db")
		logs := filepath.Join("brain", res.RestoredID, ".system_generated", "logs")
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if _, err := os.Lstat(filepath.Join(root, db) + suffix); !os.IsNotExist(err) {
				return nil, fmt.Errorf("close Antigravity database before replacing %s", db)
			}
		}
		hasReplacement := false
		for _, rel := range []string{db, filepath.Join(logs, "transcript_full.jsonl"), filepath.Join(logs, "transcript.jsonl")} {
			src := ""
			if _, err := os.Stat(filepath.Join(stage, rel)); err == nil {
				src = filepath.Join(filepath.Base(stage), rel)
				hasReplacement = true
			} else if !os.IsNotExist(err) {
				return nil, err
			}
			if err := add(src, filepath.Join(root, rel), owner != nil); err != nil {
				return nil, err
			}
		}
		if owner != nil && !hasReplacement {
			return nil, fmt.Errorf("missing Antigravity replacement conversation")
		}
		return files, nil
	}
	single := h.Format != "grok"
	if owner != nil && single && parent == nil {
		if owner.Dir == res.Dir || h.Format == "codex" {
			res.Path = owner.File
		} else if filepath.Clean(owner.File) != filepath.Clean(res.Path) {
			if err := add("", owner.File, true); err != nil {
				return nil, err
			}
		}
	}
	if owner != nil && h.Format == "grok" {
		res.Path = filepath.Join(filepath.Dir(owner.File), "summary.json")
	}
	if _, ok := h.TranscriptStore(res.Path); !ok {
		return nil, fmt.Errorf("destination %q is not indexed by %s", res.Path, h.Name)
	}
	err := filepath.WalkDir(stage, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(root, rel)
		replace := owner != nil
		if single {
			dest = res.Path
			replace = owner != nil && filepath.Clean(owner.File) == filepath.Clean(dest)
		}
		if h.Format == "grok" {
			if d.Name() == "meta.json" {
				replace = replace && parent != nil && !strings.Contains(parent.Status, "fork")
			} else {
				dest = filepath.Join(filepath.Dir(res.Path), d.Name())
			}
		}
		return add(filepath.Join(filepath.Base(stage), rel), dest, replace)
	})
	return files, err
}
