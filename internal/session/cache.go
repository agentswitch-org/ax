package session

import (
	"fmt"
	"os"
	"sync"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// v23 could cache padded omp transcripts as Pi in PI_CODING_AGENT_DIR.
const cacheVersion = 24

type cacheEntry struct {
	UsageMTime   int64      `json:"u,omitempty"`
	UsageSize    int64      `json:"us,omitempty"`
	UpdatesMTime int64      `json:"a,omitempty"`
	UpdatesSize  int64      `json:"as,omitempty"`
	MTime        int64      `json:"m"`
	Size         int64      `json:"z"`
	ByteOffset   int64      `json:"o,omitempty"`
	HeadHash     uint64     `json:"h,omitempty"`
	HasActivity  bool       `json:"ha,omitempty"`
	UnknownCost  bool       `json:"uc,omitempty"`
	LastMsgID    string     `json:"li,omitempty"`
	LastMsgTok   NormTokens `json:"lt,omitzero"`
	Format       string     `json:"f"`
	PiFamily     string     `json:"pf,omitempty"` // observed header, independent of configured reader
	IDRe         string     `json:"r"`
	Sess         Session    `json:"s"`
}

type agySummaryRow struct {
	ID         string `json:"i"`
	Title      string `json:"t,omitempty"`
	Preview    string `json:"p,omitempty"`
	Workspaces string `json:"w,omitempty"`
	Modified   string `json:"m,omitempty"`
	Parent     string `json:"r,omitempty"`
	Status     string `json:"s,omitempty"`
}

type dbCacheEntry struct {
	DBMTime      int64           `json:"dm"`
	DBSize       int64           `json:"dz"`
	WALMTime     int64           `json:"wm,omitempty"`
	WALSize      int64           `json:"wz,omitempty"`
	Sessions     []Session       `json:"s,omitempty"`
	AgyRows      []agySummaryRow `json:"ar,omitempty"`
	AgySubagents map[string]bool `json:"as,omitempty"`
}

type indexCache struct {
	Version   int                     `json:"v"`
	Entries   map[string]cacheEntry   `json:"e"`
	DBEntries map[string]dbCacheEntry `json:"d,omitempty"`
}

func indexCachePath() string {
	return axdir.StatePath(fmt.Sprintf("index-v%d.json", cacheVersion))
}

func dbFileStamp(path string) (dbMTime, dbSize, walMTime, walSize int64, ok bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, 0, 0, false
	}
	dbMTime, dbSize = fi.ModTime().UnixNano(), fi.Size()
	if wfi, err := os.Stat(path + "-wal"); err == nil {
		walMTime, walSize = wfi.ModTime().UnixNano(), wfi.Size()
	}
	return dbMTime, dbSize, walMTime, walSize, true
}

var loaded struct {
	sync.Mutex
	path      string
	mtime     int64
	size      int64
	entries   map[string]cacheEntry
	dbEntries map[string]dbCacheEntry
}

func loadIndexCache() map[string]cacheEntry {
	entries, _ := loadIndexCaches()
	return entries
}

func loadIndexCaches() (map[string]cacheEntry, map[string]dbCacheEntry) {
	p := indexCachePath()
	loaded.Lock()
	defer loaded.Unlock()
	if fi, err := os.Stat(p); err == nil {
		mt := fi.ModTime().UnixNano()
		if loaded.entries != nil && loaded.path == p && loaded.mtime == mt && loaded.size == fi.Size() {
			return loaded.entries, loaded.dbEntries
		}
		var c indexCache
		if axdir.ReadJSON(p, &c) == nil && c.Version == cacheVersion && c.Entries != nil {
			if c.DBEntries == nil {
				c.DBEntries = map[string]dbCacheEntry{}
			}
			loaded.entries, loaded.dbEntries, loaded.mtime = c.Entries, c.DBEntries, mt
			loaded.path, loaded.size = p, fi.Size()
			return c.Entries, c.DBEntries
		}
	}
	loaded.entries = nil
	loaded.dbEntries = nil
	return map[string]cacheEntry{}, map[string]dbCacheEntry{}
}

func saveIndexCache(m map[string]cacheEntry, dbm map[string]dbCacheEntry) {
	axdir.State()
	p := indexCachePath()
	if dbm == nil {
		dbm = map[string]dbCacheEntry{}
	}
	if axdir.WriteJSON(p, indexCache{Version: cacheVersion, Entries: m, DBEntries: dbm}) == nil {
		loaded.Lock()
		if fi, err := os.Stat(p); err == nil {
			loaded.path = p
			loaded.mtime = fi.ModTime().UnixNano()
			loaded.size = fi.Size()
			loaded.entries = m
			loaded.dbEntries = dbm
		} else {
			loaded.entries = nil
			loaded.dbEntries = nil
		}
		loaded.Unlock()
	}
}
