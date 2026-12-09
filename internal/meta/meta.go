package meta

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

type Meta struct {
	Name       string    `json:"name,omitempty"`
	Group      string    `json:"group,omitempty"`
	Mode       string    `json:"mode,omitempty"`
	Effort     string    `json:"effort,omitempty"`
	Labels     []string  `json:"labels,omitempty"`
	Archived   bool      `json:"archived,omitempty"`
	ArchivedAt time.Time `json:"archived_at,omitempty,omitzero"`
	Updated    time.Time `json:"updated,omitempty"`
}

func dir() string { return axdir.State("meta") }

func path(id string) string { return filepath.Join(dir(), id+".json") }

func readDir() string { return axdir.StatePath("meta") }

func readPath(id string) string { return filepath.Join(readDir(), id+".json") }

func Load(id string) Meta {
	var m Meta
	axdir.ReadJSON(readPath(id), &m)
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
	if fi, err := os.Stat(d); err == nil {
		mt := fi.ModTime().UnixNano()
		if loadAll.out != nil && loadAll.dir == d && loadAll.mtime == mt && mt <= loadAll.scanned-mtimeSlack {
			return loadAll.out
		}
		defer func() { loadAll.dir, loadAll.mtime, loadAll.scanned = d, mt, now }()
	}

	es, err := os.ReadDir(d)
	if err != nil {
		loadAll.out = nil
		return map[string]Meta{}
	}
	out := make(map[string]Meta, len(es))
	for _, e := range es {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		var m Meta
		axdir.ReadJSON(filepath.Join(d, name), &m)
		out[strings.TrimSuffix(name, ".json")] = m
	}
	loadAll.out = out
	return out
}

func Save(id string, m Meta) error {
	m.Updated = time.Now()
	if err := axdir.WriteJSON(path(id), m); err != nil {
		return err
	}
	invalidateLoadAll()
	return nil
}

func Update(id string, fn func(*Meta)) error {
	file := path(id)
	lock, err := os.OpenFile(file+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := axdir.Lock(lock, true); err != nil {
		return err
	}
	m := new(Meta)
	if err := axdir.ReadJSON(file, &m); err != nil && !os.IsNotExist(err) {
		return err
	}
	if m == nil {
		return fmt.Errorf("metadata must contain a JSON object")
	}
	fn(m)
	return Save(id, *m)
}

func SetArchived(id string, archived bool) error {
	return Update(id, func(m *Meta) {
		if archived && !m.Archived {
			m.ArchivedAt = time.Now()
		} else if !archived {
			m.ArchivedAt = time.Time{}
		}
		m.Archived = archived
	})
}

func invalidateLoadAll() {
	loadAll.Lock()
	defer loadAll.Unlock()
	loadAll.out = nil
	loadAll.dir = ""
	loadAll.mtime = 0
	loadAll.scanned = 0
}
