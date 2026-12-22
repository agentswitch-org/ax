package meta

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func Load(id string) Meta {
	if axdir.ValidateSessionID(id) != nil {
		return Meta{}
	}
	m, err := readMeta(readPath(id))
	if err != nil && !os.IsNotExist(err) {
		axlog.Printf("read metadata %q: %v", id, err)
		loadAll.Lock()
		defer loadAll.Unlock()
		if loadAll.dir == readDir() {
			return loadAll.out[id]
		}
	}
	return m
}

var loadAll struct {
	sync.Mutex
	dir     string
	mtime   int64
	scanned int64
	out     map[string]Meta
}

const mtimeSlack = int64(2 * time.Second)

func LoadAll() map[string]Meta {
	d := readDir()

	loadAll.Lock()
	defer loadAll.Unlock()
	now := time.Now().UnixNano()
	var mt int64
	if fi, err := os.Stat(d); err == nil {
		mt = fi.ModTime().UnixNano()
		if loadAll.out != nil && loadAll.dir == d && loadAll.mtime == mt && mt <= loadAll.scanned-mtimeSlack {
			return loadAll.out
		}
	}

	es, err := os.ReadDir(d)
	if err != nil {
		if !os.IsNotExist(err) {
			axlog.Printf("read metadata directory: %v", err)
			if loadAll.dir == d && loadAll.out != nil {
				return loadAll.out
			}
		}
		loadAll.out = nil
		return map[string]Meta{}
	}
	out := make(map[string]Meta, len(es))
	for _, e := range es {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if axdir.ValidateSessionID(id) != nil {
			continue
		}
		m, err := readMeta(filepath.Join(d, name))
		if err != nil {
			mt = 0
			axlog.Printf("read metadata %q: %v", id, err)
			if prev, ok := loadAll.out[id]; ok && loadAll.dir == d {
				out[id] = prev
			}
			continue
		}
		out[id] = m
	}
	loadAll.dir, loadAll.mtime, loadAll.scanned = d, mt, now
	loadAll.out = out
	return out
}

// LoadForIDs loads metadata only for the requested session IDs, avoiding
// reading hundreds of orphaned metadata files on cold CLI starts.
func LoadForIDs(ids []string) map[string]Meta {
	if len(ids) == 0 {
		return map[string]Meta{}
	}
	d := readDir()
	loadAll.Lock()
	if fi, err := os.Stat(d); err == nil {
		mt := fi.ModTime().UnixNano()
		if loadAll.out != nil && loadAll.dir == d && loadAll.mtime == mt && mt <= loadAll.scanned-mtimeSlack {
			cached := loadAll.out
			loadAll.Unlock()
			return cached
		}
	}
	loadAll.Unlock()

	entries, err := os.ReadDir(d)
	if err != nil {
		if !os.IsNotExist(err) {
			axlog.Printf("read metadata directory: %v", err)
		}
		return map[string]Meta{}
	}
	present := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasSuffix(name, ".json") {
			present[strings.TrimSuffix(name, ".json")] = struct{}{}
		}
	}
	out := make(map[string]Meta, min(len(ids), len(present)))
	for _, id := range ids {
		if _, dup := out[id]; dup {
			continue
		}
		if _, ok := present[id]; !ok || axdir.ValidateSessionID(id) != nil {
			continue
		}
		m, err := readMeta(filepath.Join(d, id+".json"))
		if err != nil {
			axlog.Printf("read metadata %q: %v", id, err)
			continue
		}
		out[id] = m
	}
	return out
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
	invalidateLoadAll()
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
	loadAll.mtime = 0
	loadAll.scanned = 0
}
