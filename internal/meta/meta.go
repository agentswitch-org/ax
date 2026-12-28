package meta

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
)

type Meta struct {
	Name         string    `json:"name,omitempty"`
	Group        string    `json:"group,omitempty"`
	Mode         string    `json:"mode,omitempty"`
	Effort       string    `json:"effort,omitempty"`
	Labels       []string  `json:"labels,omitempty"`
	Archived     bool      `json:"archived,omitempty"`
	ArchivedAt   time.Time `json:"archived_at,omitzero"`
	ArchiveEdit  time.Time `json:"archive_edit,omitzero"`
	ArchiveOwner string    `json:"archive_owner,omitempty"`
	RestoredFrom string    `json:"restored_from,omitempty"`
	Updated      time.Time `json:"updated,omitempty"`
}

func dir() string { return axdir.State("meta") }

func path(id string) string { return filepath.Join(dir(), id+".json") }

func readDir() string { return axdir.StatePath("meta") }

func readPath(id string) string { return filepath.Join(readDir(), id+".json") }

func readMeta(file string) (Meta, error) {
	var m *Meta
	if err := axdir.ReadJSON(file, &m); err != nil {
		return Meta{}, err
	}
	if m == nil {
		return Meta{}, fmt.Errorf("metadata must contain a JSON object")
	}
	return *m, nil
}

// ReadRevision never substitutes cached data for an unreadable record.
// With lock set, the caller holds this revision until it closes the file.
func ReadRevision(id string, lock bool) (Meta, *os.File, error) {
	if err := axdir.ValidateSessionID(id); err != nil {
		return Meta{}, nil, err
	}
	var guard *os.File
	var err error
	if lock {
		guard, err = axdir.AcquireLock(path(id)+".lock", false)
		if err != nil {
			return Meta{}, nil, err
		}
	}
	m, err := readMeta(readPath(id))
	if err != nil && !os.IsNotExist(err) {
		if guard != nil {
			guard.Close()
		}
		return Meta{}, nil, err
	}
	return m, guard, nil
}

func Load(id string) Meta {
	if axdir.ValidateSessionID(id) != nil {
		return Meta{}
	}
	m, err := readMeta(readPath(id))
	if err != nil && !os.IsNotExist(err) {
		axlog.Printf("read metadata %q: %v", id, err)
		// Preserve the last good decode for malformed JSON, never for lost access.
		if _, failedRead := errors.AsType[*os.PathError](err); failedRead {
			return Meta{}
		}
		loadAll.Lock()
		defer loadAll.Unlock()
		if loadAll.dir == readDir() {
			return loadAll.out[id]
		}
	}
	return m
}

type metaFileEntry struct {
	stamp   axdir.FileStamp
	settled bool
	meta    Meta
}

var loadAll struct {
	sync.Mutex
	dir        string
	mtime      int64
	scanned    int64
	out        map[string]Meta
	dirStamp   axdir.FileStamp
	dirSettled bool
	present    map[string]string
	files      map[string]metaFileEntry
	gen        uint64
}

func resetMetaCacheLocked(d string) {
	loadAll.dir = d
	loadAll.mtime, loadAll.scanned = 0, 0
	loadAll.out, loadAll.present, loadAll.files = nil, nil, nil
	loadAll.dirStamp, loadAll.dirSettled = axdir.FileStamp{}, false
	loadAll.gen++
}

func refreshMetaDir(d string, readStart time.Time) (present map[string]string, dirChanged bool, snapGen uint64, err error) {
	dirSt, err := axdir.StatPath(d)
	if err != nil {
		if os.IsNotExist(err) {
			loadAll.Lock()
			if loadAll.dir == d {
				resetMetaCacheLocked("")
			}
			loadAll.Unlock()
		}
		return nil, false, 0, err
	}

	loadAll.Lock()
	if loadAll.dir != d {
		resetMetaCacheLocked(d)
	}
	if loadAll.present != nil && loadAll.dirSettled && loadAll.mtime != 0 && loadAll.dirStamp == dirSt {
		present, snapGen = loadAll.present, loadAll.gen
		loadAll.Unlock()
		return present, false, snapGen, nil
	}
	snapGen = loadAll.gen
	loadAll.Unlock()

	entries, err := os.ReadDir(d)
	if err != nil {
		if os.IsNotExist(err) {
			loadAll.Lock()
			if loadAll.dir == d && loadAll.gen == snapGen {
				resetMetaCacheLocked("")
			}
			loadAll.Unlock()
		}
		return nil, false, 0, err
	}

	present = make(map[string]string, len(entries))
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if axdir.ValidateSessionID(id) != nil {
			continue
		}
		present[id] = filepath.Join(d, name)
	}
	dirSettled := dirSt.SettledAt(readStart)

	loadAll.Lock()
	if loadAll.dir == d && loadAll.gen == snapGen {
		dirChanged = loadAll.present == nil || len(loadAll.present) != len(present)
		if !dirChanged {
			for id := range present {
				if _, ok := loadAll.present[id]; !ok {
					dirChanged = true
					break
				}
			}
		}
		for id := range loadAll.files {
			if _, ok := present[id]; !ok {
				delete(loadAll.files, id)
				dirChanged = true
			}
		}
		if dirChanged {
			loadAll.out = nil
		}
		loadAll.present = present
		loadAll.dirStamp, loadAll.dirSettled = dirSt, dirSettled
		loadAll.mtime, loadAll.scanned = dirSt.MTimeNano(), readStart.UnixNano()
	} else {
		dirChanged = true
	}
	loadAll.Unlock()
	return present, dirChanged, snapGen, nil
}

type metaTask struct {
	id       string
	path     string
	stamp    axdir.FileStamp
	settled  bool
	hasCache bool
	meta     Meta
	include  bool
	updated  bool
	evict    bool
	missing  bool
}

func runTasks(tasks []metaTask, fn func(*metaTask)) {
	if len(tasks) < 64 {
		for i := range tasks {
			fn(&tasks[i])
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(4, runtime.GOMAXPROCS(0), len(tasks)) {
		wg.Go(func() {
			for i := int(next.Add(1) - 1); i < len(tasks); i = int(next.Add(1) - 1) {
				fn(&tasks[i])
			}
		})
	}
	wg.Wait()
}

func applyMetaTaskUpdates(d string, snapGen uint64, tasks []metaTask) {
	loadAll.Lock()
	if loadAll.dir == d && loadAll.gen == snapGen {
		loadAll.out = nil
		if loadAll.files == nil {
			loadAll.files = make(map[string]metaFileEntry, len(tasks))
		}
		for i := range tasks {
			t := &tasks[i]
			if t.evict {
				delete(loadAll.files, t.id)
				if t.missing {
					loadAll.dirSettled, loadAll.mtime = false, 0
				}
			} else if t.updated {
				loadAll.files[t.id] = metaFileEntry{stamp: t.stamp, settled: t.settled, meta: t.meta}
			}
		}
	}
	loadAll.Unlock()
}

func LoadAll() map[string]Meta {
	d := readDir()
	readStart := time.Now()
	present, dirChanged, snapGen, err := refreshMetaDir(d, readStart)
	if err != nil {
		if !os.IsNotExist(err) {
			axlog.Printf("read metadata directory: %v", err)
		}
		return map[string]Meta{}
	}
	if len(present) == 0 {
		loadAll.Lock()
		if loadAll.dir == d && loadAll.gen == snapGen {
			loadAll.out = map[string]Meta{}
		}
		loadAll.Unlock()
		return map[string]Meta{}
	}

	loadAll.Lock()
	sameDir := loadAll.dir == d
	var cachedAll, prevOut map[string]Meta
	if sameDir {
		prevOut = loadAll.out
		if !dirChanged {
			cachedAll = loadAll.out
		}
	}
	tasks := make([]metaTask, 0, len(present))
	for id, p := range present {
		t := metaTask{id: id, path: p}
		if sameDir {
			if e, ok := loadAll.files[id]; ok {
				t.stamp, t.settled, t.hasCache, t.meta = e.stamp, e.settled, true, e.meta
			}
		}
		tasks = append(tasks, t)
	}
	loadAll.Unlock()

	runTasks(tasks, func(t *metaTask) {
		st, err := axdir.StatPath(t.path)
		if err == nil && t.hasCache && t.settled && st == t.stamp {
			t.include = true
			return
		}
		if err != nil && os.IsNotExist(err) {
			t.evict, t.missing = true, true
			return
		}
		m, rerr := readMeta(t.path)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				t.evict, t.missing = true, true
				return
			}
			axlog.Printf("read metadata %q: %v", t.id, rerr)
			t.evict = true
			_, failedRead := errors.AsType[*os.PathError](rerr)
			if prev, ok := prevOut[t.id]; ok && !failedRead {
				t.meta, t.include = prev, true
			}
			return
		}
		t.meta, t.stamp, t.settled, t.include, t.updated = m, st, st.SettledAt(readStart), true, true
	})

	anyChange := dirChanged
	included := 0
	for i := range tasks {
		if tasks[i].updated || tasks[i].evict {
			anyChange = true
		}
		if tasks[i].include {
			included++
		}
	}
	if !anyChange && cachedAll != nil {
		return cachedAll
	}
	if anyChange {
		applyMetaTaskUpdates(d, snapGen, tasks)
	}
	out := make(map[string]Meta, included)
	for i := range tasks {
		if tasks[i].include {
			out[tasks[i].id] = tasks[i].meta
		}
	}
	loadAll.Lock()
	if loadAll.dir == d && loadAll.gen == snapGen {
		loadAll.out = out
	}
	loadAll.Unlock()
	return out
}

func loadMetaForIDs(ids []string) ([]metaTask, []int32) {
	if len(ids) == 0 {
		return nil, nil
	}
	d := readDir()
	readStart := time.Now()
	present, dirChanged, snapGen, err := refreshMetaDir(d, readStart)
	if err != nil {
		if !os.IsNotExist(err) {
			axlog.Printf("read metadata directory: %v", err)
		}
		return nil, nil
	}
	if len(present) == 0 {
		return nil, nil
	}

	tasks := make([]metaTask, 0, min(len(ids), len(present)))
	taskIdx := make([]int32, len(ids))
	var seen map[string]int32
	if len(ids) > 1 {
		seen = make(map[string]int32, min(len(ids), len(present)))
	}

	loadAll.Lock()
	sameDir := loadAll.dir == d
	for i, id := range ids {
		p, ok := present[id]
		if !ok {
			taskIdx[i] = -1
			continue
		}
		if seen != nil {
			if existing, dup := seen[id]; dup {
				taskIdx[i] = existing
				continue
			}
		}
		ti := int32(len(tasks))
		if seen != nil {
			seen[id] = ti
		}
		taskIdx[i] = ti
		t := metaTask{id: id, path: p}
		if sameDir {
			if e, ok := loadAll.files[id]; ok {
				t.stamp, t.settled, t.hasCache, t.meta = e.stamp, e.settled, true, e.meta
			}
		}
		tasks = append(tasks, t)
	}
	loadAll.Unlock()

	if len(tasks) == 0 {
		return nil, nil
	}

	runTasks(tasks, func(t *metaTask) {
		st, err := axdir.StatPath(t.path)
		if err != nil {
			t.evict = true
			if os.IsNotExist(err) {
				t.missing = true
			} else {
				axlog.Printf("read metadata %q: %v", t.id, err)
			}
			return
		}
		if t.hasCache && t.settled && st == t.stamp {
			t.include = true
			return
		}
		m, err := readMeta(t.path)
		if err != nil {
			t.evict = true
			if os.IsNotExist(err) {
				t.missing = true
			} else {
				axlog.Printf("read metadata %q: %v", t.id, err)
			}
			return
		}
		t.meta, t.stamp, t.settled, t.include, t.updated = m, st, st.SettledAt(readStart), true, true
	})

	anyChange := dirChanged
	for i := range tasks {
		if tasks[i].updated || tasks[i].evict {
			anyChange = true
			break
		}
	}
	if anyChange {
		applyMetaTaskUpdates(d, snapGen, tasks)
	}
	return tasks, taskIdx
}

// LoadForIDs loads metadata only for the requested session IDs, avoiding
// reading hundreds of orphaned metadata files on cold CLI starts.
func LoadForIDs(ids []string) map[string]Meta {
	tasks, _ := loadMetaForIDs(ids)
	if len(tasks) == 0 {
		return map[string]Meta{}
	}
	included := 0
	for i := range tasks {
		if tasks[i].include {
			included++
		}
	}
	out := make(map[string]Meta, included)
	for i := range tasks {
		if tasks[i].include {
			out[tasks[i].id] = tasks[i].meta
		}
	}
	return out
}

// VisitForIDs invokes fn for each index i in ids whose session ID has valid
// metadata, avoiding constructing an intermediate map[string]Meta.
func VisitForIDs(ids []string, fn func(i int, m Meta)) {
	tasks, taskIdx := loadMetaForIDs(ids)
	for i, ti := range taskIdx {
		if ti >= 0 && tasks[ti].include {
			fn(i, tasks[ti].meta)
		}
	}
}

func Save(id string, m Meta) error {
	if err := axdir.ValidateSessionID(id); err != nil {
		return err
	}
	return axdir.WithLock(path(id)+".lock", func() error {
		return saveUnlocked(id, m)
	})
}

func saveUnlocked(id string, m Meta) error {
	m.Updated = time.Now()
	if err := axdir.WriteJSON(path(id), m); err != nil {
		return err
	}
	invalidateLoadAllFor(id)
	return nil
}

func Update(id string, fn func(*Meta)) error {
	if err := axdir.ValidateSessionID(id); err != nil {
		return err
	}
	file := path(id)
	return axdir.WithLock(file+".lock", func() error {
		m, err := readMeta(file)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		fn(&m)
		return saveUnlocked(id, m)
	})
}

// ErrChanged means an edit won the race with a confirmed archive.
var ErrChanged = errors.New("Session metadata changed")

// ArchiveBatch pins the revisions of sorted, unique saved Session IDs before
// commit. A concurrent edit vetoes the whole plan. Unreadable records are
// never overwritten; like write failures, they are reported per Session.
func ArchiveBatch(ctx context.Context, ids []string, expected map[string]Meta, commit func() error) (map[string]error, error) {
	return UpdateBatch(ctx, ids, expected, commit, func(_ string, m *Meta) {
		m.SetArchive(true, "")
	})
}

// UpdateBatch atomically pins the on-disk metadata for ids across processes:
//  1. Validates and sorts ids, acquiring every <id>.json.lock in sorted order
//     before reading any file.
//  2. Verifies on-disk readMeta against expected[id] (never silently treating
//     read errors as empty Meta{}). Any lock contention, revision mismatch, or
//     corruption of a previously readable record returns ErrChanged before
//     beforeWrite is invoked.
//  3. Invokes beforeWrite while holding all metadata locks (e.g., to check
//     expiry/cancellation and consume a confirmation token).
//  4. Applies mutate and persists every eligible ID without early abort once
//     beforeWrite commits, reporting per-ID write/read failures in failed.
func UpdateBatch(ctx context.Context, ids []string, expected map[string]Meta, beforeWrite func() error, mutate func(id string, m *Meta)) (map[string]error, error) {
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	failed := make(map[string]error)

	// Pass 1: validate IDs and acquire every metadata lock in sorted order.
	for i, id := range sorted {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := axdir.ValidateSessionID(id); err != nil {
			return nil, err
		}
		if _, ok := expected[id]; !ok || (i > 0 && sorted[i-1] >= id) {
			return nil, ErrChanged
		}
		lock, err := axdir.AcquireLock(path(id)+".lock", false)
		if errors.Is(err, axdir.ErrLocked) {
			return nil, ErrChanged
		}
		if err != nil {
			failed[id] = err
			continue
		}
		defer lock.Close()
	}

	// Pass 2: with all locks held, compare on-disk metadata against expected.
	for _, id := range sorted {
		if failed[id] != nil {
			continue
		}
		want := expected[id]
		current, err := readMeta(path(id))
		if err != nil && !os.IsNotExist(err) {
			// Never silently treat unreadable metadata as empty Meta{}.
			// If a previously readable record became unreadable, veto the batch.
			// If no record existed at preview (e.g., obstructed path), record
			// a per-ID failure and never overwrite it.
			if !reflect.DeepEqual(want, Meta{}) {
				return nil, ErrChanged
			}
			failed[id] = err
			continue
		}
		if !reflect.DeepEqual(current, want) {
			return nil, ErrChanged
		}
	}

	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return nil, err
		}
	}

	// Pass 3: committed — apply mutate and save every unlocked record without early abort.
	for _, id := range sorted {
		if failed[id] != nil {
			continue
		}
		m := expected[id]
		m.Labels = slices.Clone(m.Labels)
		if mutate != nil {
			mutate(id, &m)
		}
		if err := saveUnlocked(id, m); err != nil {
			failed[id] = err
		}
	}
	return failed, nil
}

func SetArchived(id string, archived bool, owner string) error {
	return Update(id, func(m *Meta) { m.SetArchive(archived, owner) })
}

// SetArchive records the last visibility edit independently of renames and
// labels. A routed, not-yet-indexed Session can have both UUID and pane edits.
func (m *Meta) SetArchive(archived bool, owner string) {
	m.ArchiveEdit = time.Now().UTC()
	if archived && (!m.Archived || m.ArchiveOwner != owner) {
		m.ArchivedAt = m.ArchiveEdit
	} else if !archived {
		m.ArchivedAt = time.Time{}
	}
	m.Archived, m.ArchiveOwner = archived, owner
}

func invalidateLoadAll() {
	loadAll.Lock()
	defer loadAll.Unlock()
	loadAll.gen++
	loadAll.mtime, loadAll.scanned = 0, 0
	loadAll.dirSettled = false
	loadAll.out, loadAll.files = nil, nil
}

func invalidateLoadAllFor(id string) {
	loadAll.Lock()
	defer loadAll.Unlock()
	loadAll.gen++
	loadAll.mtime, loadAll.scanned = 0, 0
	loadAll.dirSettled = false
	loadAll.out = nil
	delete(loadAll.files, id)
}
