package session

import (
	"fmt"
	"os"
	"sync"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// Rebuild pre-failure activity states and OpenCode preview paths.
const cacheVersion = 25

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

	OpenCodeUpdated []int64 `json:"ou,omitempty"` // aligned with Sessions; private fields aren't serialized
}

func (c dbCacheEntry) matches(dbMTime, dbSize, walMTime, walSize int64) bool {
	return c.DBMTime == dbMTime && c.DBSize == dbSize && c.WALMTime == walMTime && c.WALSize == walSize
}

type indexCache struct {
	Version   int                     `json:"v"`
	Entries   map[string]cacheEntry   `json:"e"`
	DBEntries map[string]dbCacheEntry `json:"d,omitempty"`
}

var indexCacheFile = fmt.Sprintf("index-v%d.json", cacheVersion)

func indexCachePath() string {
	return axdir.StatePath(indexCacheFile)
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

type transcriptStamp struct {
	stamp        axdir.FileStamp
	updatesStamp axdir.FileStamp
	usageStamp   axdir.FileStamp
	settled      bool
}

var loaded struct {
	sync.Mutex
	path       string
	mtime      int64
	size       int64
	stamp      axdir.FileStamp
	entries    map[string]cacheEntry
	dbEntries  map[string]dbCacheEntry
	fileStamps map[string]transcriptStamp
	gen        uint64
}

func loadIndexCache() map[string]cacheEntry {
	entries, _, _, _ := loadIndexCaches()
	return entries
}

func loadIndexCaches() (map[string]cacheEntry, map[string]dbCacheEntry, map[string]transcriptStamp, uint64) {
	p := indexCachePath()
	st, err := axdir.StatPath(p)
	loaded.Lock()
	defer loaded.Unlock()
	if err == nil {
		mt := st.MTimeNano()
		if loaded.entries != nil && loaded.path == p && loaded.mtime == mt && loaded.size == st.Size && loaded.stamp == st {
			return loaded.entries, loaded.dbEntries, loaded.fileStamps, loaded.gen
		}
		var c indexCache
		if axdir.ReadJSON(p, &c) == nil && c.Version == cacheVersion && c.Entries != nil {
			if c.DBEntries == nil {
				c.DBEntries = map[string]dbCacheEntry{}
			}
			loaded.entries, loaded.dbEntries, loaded.mtime = c.Entries, c.DBEntries, mt
			loaded.path, loaded.size, loaded.stamp = p, st.Size, st
			loaded.fileStamps = nil
			loaded.gen++
			return c.Entries, c.DBEntries, nil, loaded.gen
		}
	}
	loaded.entries = nil
	loaded.dbEntries = nil
	loaded.fileStamps = nil
	loaded.stamp = axdir.FileStamp{}
	loaded.gen++
	return map[string]cacheEntry{}, map[string]dbCacheEntry{}, nil, loaded.gen
}

func updateLoadedFileStamps(gen uint64, stamps map[string]transcriptStamp) {
	loaded.Lock()
	if loaded.entries != nil && loaded.gen == gen {
		loaded.fileStamps = stamps
	}
	loaded.Unlock()
}

func saveIndexCache(m map[string]cacheEntry, dbm map[string]dbCacheEntry, stamps map[string]transcriptStamp) {
	axdir.State()
	p := indexCachePath()
	if dbm == nil {
		dbm = map[string]dbCacheEntry{}
	}
	if axdir.WriteJSON(p, indexCache{Version: cacheVersion, Entries: m, DBEntries: dbm}) == nil {
		st, err := axdir.StatPath(p)
		loaded.Lock()
		if err == nil {
			loaded.path = p
			loaded.mtime = st.MTimeNano()
			loaded.size = st.Size
			loaded.stamp = st
			loaded.entries = m
			loaded.dbEntries = dbm
			loaded.fileStamps = stamps
		} else {
			loaded.entries = nil
			loaded.dbEntries = nil
			loaded.fileStamps = nil
			loaded.stamp = axdir.FileStamp{}
		}
		loaded.gen++
		loaded.Unlock()
	}
}
