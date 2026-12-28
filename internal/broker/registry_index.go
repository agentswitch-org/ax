package broker

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func registryKey(harness, id string) [sha256.Size]byte {
	return sha256.Sum256([]byte(harness + "\x00" + id))
}

func registryPath(harness, id string) string {
	key := registryKey(harness, id)
	return axdir.StatePath("clients", hex.EncodeToString(key[:])+".json")
}

// ClientHistoryIndex reads historical hints for local Sessions only. Keep a
// zero-value index across inventory refreshes. It never contacts supervisors.
type ClientHistoryIndex struct {
	mu    sync.Mutex
	dir   string
	stamp os.FileInfo
	files map[[sha256.Size]byte]*historyFile
}

type historyFile struct {
	name    string
	checked bool
	stamp   os.FileInfo
	history *ClientRegistry
}

// Refresh checks the directory once per inventory pass. Registry writes are
// atomic renames: an unchanged directory means no files need revalidation.
// Missing or unreadable state clears hints rather than retaining stale rows.
func (idx *ClientHistoryIndex) Refresh() {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	dir := axdir.StatePath("clients")
	stamp, err := os.Stat(dir)
	if err != nil || !stamp.IsDir() {
		idx.stamp, idx.files = nil, nil
		return
	}
	if idx.dir == dir && idx.stamp != nil && os.SameFile(idx.stamp, stamp) && idx.stamp.ModTime().Equal(stamp.ModTime()) {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		idx.stamp, idx.files = nil, nil
		return
	}
	files := make(map[[sha256.Size]byte]*historyFile, len(entries))
	for _, entry := range entries {
		base, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || len(base) != sha256.Size*2 || !entry.Type().IsRegular() {
			continue
		}
		var key [sha256.Size]byte
		if _, err := hex.Decode(key[:], []byte(base)); err != nil {
			continue
		}
		f := idx.files[key]
		if f == nil || idx.dir != dir {
			f = &historyFile{name: entry.Name()}
		}
		f.checked = false
		files[key] = f
	}
	idx.dir, idx.stamp, idx.files = dir, stamp, files
}

// Lookup returns a shared, read-only history, or nil if unavailable. Never
// infer current connections, ownership or an input route from this result.
// Untracked Sessions cost a map miss, not a filesystem probe.
func (idx *ClientHistoryIndex) Lookup(harness, id string) *ClientRegistry {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if len(idx.files) == 0 || harness == "" || strings.IndexByte(harness, 0) >= 0 || axdir.ValidateSessionID(id) != nil {
		return nil
	}
	f := idx.files[registryKey(harness, id)]
	if f == nil {
		return nil
	}
	if f.checked {
		return f.history
	}
	path := filepath.Join(idx.dir, f.name)
	stamp, err := os.Lstat(path)
	if err != nil || !stamp.Mode().IsRegular() {
		return nil
	}
	f.checked = true
	if f.stamp != nil && os.SameFile(f.stamp, stamp) && f.stamp.ModTime().Equal(stamp.ModTime()) && f.stamp.Size() == stamp.Size() {
		return f.history
	}
	var history ClientRegistry
	if axdir.ReadJSON(path, &history) != nil {
		f.stamp, f.history = nil, nil
		return nil
	}
	// Live status belongs exclusively to the current supervisor.
	history.ConnectedCount, history.UnknownConnections = 0, 0
	for i := range history.Clients {
		history.Clients[i].Connected = false
	}
	f.stamp, f.history = stamp, &history
	return f.history
}
