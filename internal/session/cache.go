package session

import (
	"os"
	"sync"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const cacheVersion = 20

type cacheEntry struct {
	UsageMTime   int64   `json:"u,omitempty"`
	UpdatesMTime int64   `json:"a,omitempty"`
	MTime        int64   `json:"m"`
	Size         int64   `json:"z"`
	Format       string  `json:"f"`
	IDRe         string  `json:"r"`
	Sess         Session `json:"s"`
}

type indexCache struct {
	Version int                   `json:"v"`
	Entries map[string]cacheEntry `json:"e"`
}

func indexCachePath() string {
	return axdir.StatePath("index.json")
}

var loaded struct {
	sync.Mutex
	path    string
	mtime   int64
	size    int64
	entries map[string]cacheEntry
}

func loadIndexCache() map[string]cacheEntry {
	p := indexCachePath()
	loaded.Lock()
	defer loaded.Unlock()
	if fi, err := os.Stat(p); err == nil {
		mt := fi.ModTime().UnixNano()
		if loaded.entries != nil && loaded.path == p && loaded.mtime == mt && loaded.size == fi.Size() {
			return loaded.entries
		}
		var c indexCache
		if axdir.ReadJSON(p, &c) == nil && c.Version == cacheVersion && c.Entries != nil {
			loaded.entries, loaded.mtime = c.Entries, mt
			loaded.path, loaded.size = p, fi.Size()
			return c.Entries
		}
	}
	loaded.entries = nil
	return map[string]cacheEntry{}
}

func saveIndexCache(m map[string]cacheEntry) {
	axdir.State()
	if axdir.WriteJSON(indexCachePath(), indexCache{Version: cacheVersion, Entries: m}) == nil {
		loaded.Lock()
		loaded.entries = nil
		loaded.Unlock()
	}
}
