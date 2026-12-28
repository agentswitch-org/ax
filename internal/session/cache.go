package session

import (
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// Earlier entries did not persist file identity or change time.
const cacheVersion = 26

type cacheEntry struct {
	Stamp       axdir.FileStamp `json:"st"`
	Updates     axdir.FileStamp `json:"a,omitzero"`
	Usage       axdir.FileStamp `json:"u,omitzero"`
	Settled     bool            `json:"ok"`
	ByteOffset  int64           `json:"o,omitempty"`
	HeadHash    uint64          `json:"h,omitempty"`
	HasActivity bool            `json:"ha,omitempty"`
	UnknownCost bool            `json:"uc,omitempty"`
	LastMsgID   string          `json:"li,omitempty"`
	LastMsgTok  NormTokens      `json:"lt,omitzero"`
	Format      string          `json:"f"`
	PiFamily    string          `json:"pf,omitempty"` // observed header, independent of configured reader
	IDRe        string          `json:"r"`
	Sess        Session         `json:"s"`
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

type databaseStamp struct {
	DB      axdir.FileStamp `json:"db"`
	WAL     axdir.FileStamp `json:"wal,omitzero"`
	Settled bool            `json:"ok"`
}

type dbCacheEntry struct {
	Stamp        databaseStamp   `json:"st"`
	Sessions     []Session       `json:"s,omitempty"`
	AgyRows      []agySummaryRow `json:"ar,omitempty"`
	AgySubagents map[string]bool `json:"as,omitempty"`

	OpenCodeUpdated  []int64                    `json:"ou,omitempty"` // aligned with Sessions; private fields aren't serialized
	OpenCodeSidecars map[string]axdir.FileStamp `json:"os,omitempty"`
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

func dbFileStamp(path string) databaseStamp {
	start := time.Now()
	db, err := axdir.StatPath(path)
	if err != nil || !db.IsReg {
		return databaseStamp{}
	}
	wal, err := axdir.StatPath(path + "-wal")
	return databaseStamp{
		DB: db, WAL: wal,
		Settled: db.SettledAt(start) && (os.IsNotExist(err) || wal.SettledAt(start)),
	}
}

var loaded struct {
	sync.Mutex
	path      string
	stamp     axdir.FileStamp
	entries   map[string]cacheEntry
	dbEntries map[string]dbCacheEntry
}

func loadIndexCache() map[string]cacheEntry {
	entries, _ := loadIndexCaches()
	return entries
}

func loadIndexCaches() (map[string]cacheEntry, map[string]dbCacheEntry) {
	p := indexCachePath()
	st, err := axdir.StatPath(p)
	loaded.Lock()
	defer loaded.Unlock()
	if err == nil {
		if loaded.entries != nil && loaded.path == p && st.HasCTime && loaded.stamp == st {
			return loaded.entries, loaded.dbEntries
		}
		var c indexCache
		if axdir.ReadJSON(p, &c) == nil && c.Version == cacheVersion && c.Entries != nil {
			if c.DBEntries == nil {
				c.DBEntries = map[string]dbCacheEntry{}
			}
			loaded.entries, loaded.dbEntries = c.Entries, c.DBEntries
			loaded.path, loaded.stamp = p, st
			return c.Entries, c.DBEntries
		}
	}
	loaded.entries, loaded.dbEntries = nil, nil
	return map[string]cacheEntry{}, map[string]dbCacheEntry{}
}

func saveIndexCache(m map[string]cacheEntry, dbm map[string]dbCacheEntry) {
	axdir.State()
	p := indexCachePath()
	if dbm == nil {
		dbm = map[string]dbCacheEntry{}
	}
	if axdir.WriteJSON(p, indexCache{Version: cacheVersion, Entries: m, DBEntries: dbm}) == nil {
		st, err := axdir.StatPath(p)
		loaded.Lock()
		if err == nil {
			loaded.path, loaded.stamp = p, st
			loaded.entries, loaded.dbEntries = m, dbm
		} else {
			loaded.entries, loaded.dbEntries = nil, nil
		}
		loaded.Unlock()
	}
}
