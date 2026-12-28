package meta

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func openedName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// FirstSeenAt is a last resort for Sessions without a clock. Creating the
// marker once keeps polling and reopening AX from advancing the observation.
func FirstSeenAt(key string) time.Time {
	path := axdir.StatePath("first-seen", openedName(key))
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	if err := axdir.WriteFileExclusive(path, nil, 0600); err == nil || os.IsExist(err) {
		if info, err := os.Stat(path); err == nil {
			return info.ModTime()
		}
	}
	return time.Time{}
}

func OpenedAt(key string) time.Time {
	data, err := os.ReadFile(axdir.StatePath("opened", openedName(key)))
	if err != nil {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	return at
}

// OpenedMap holds all recorded session-open timestamps loaded in a single
// directory scan, avoiding N per-session file stats/opens during indexing.
type OpenedMap map[string]time.Time

type openedEntry struct {
	stamp   axdir.FileStamp
	settled bool
	valid   bool
	at      time.Time
}

type openedItem struct {
	name, path string
}

var openedCache struct {
	sync.Mutex
	dir        string
	dirStamp   axdir.FileStamp
	dirSettled bool
	present    []openedItem
	files      map[string]openedEntry
	out        OpenedMap
	gen        uint64
}

func resetOpenedCacheLocked(d string) {
	openedCache.dir = d
	openedCache.dirStamp, openedCache.dirSettled = axdir.FileStamp{}, false
	openedCache.present, openedCache.files, openedCache.out = nil, nil, nil
	openedCache.gen++
}

func invalidateOpened(name string) {
	openedCache.Lock()
	defer openedCache.Unlock()
	openedCache.gen++
	openedCache.dirSettled = false
	openedCache.out = nil
	delete(openedCache.files, name)
}

func LoadAllOpened() OpenedMap {
	d := axdir.StatePath("opened")
	readStart := time.Now()
	dirSt, err := axdir.StatPath(d)
	if err != nil {
		if os.IsNotExist(err) {
			openedCache.Lock()
			if openedCache.dir == d {
				resetOpenedCacheLocked("")
			}
			openedCache.Unlock()
		}
		return nil
	}

	var present []openedItem
	var dirChanged bool
	var snapGen uint64
	openedCache.Lock()
	if openedCache.dir != d {
		resetOpenedCacheLocked(d)
	}
	if openedCache.dirSettled && openedCache.dirStamp == dirSt {
		present, snapGen = openedCache.present, openedCache.gen
		openedCache.Unlock()
	} else {
		snapGen = openedCache.gen
		openedCache.Unlock()
		entries, err := os.ReadDir(d)
		if err != nil {
			if os.IsNotExist(err) {
				openedCache.Lock()
				if openedCache.dir == d && openedCache.gen == snapGen {
					resetOpenedCacheLocked("")
				}
				openedCache.Unlock()
			}
			return nil
		}
		present = make([]openedItem, 0, len(entries))
		presentSet := make(map[string]struct{}, len(entries))
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			name := e.Name()
			present = append(present, openedItem{name: name, path: filepath.Join(d, name)})
			presentSet[name] = struct{}{}
		}
		dirSettled := dirSt.SettledAt(readStart)
		openedCache.Lock()
		if openedCache.dir == d && openedCache.gen == snapGen {
			dirChanged = len(openedCache.present) != len(present)
			if !dirChanged {
				for i := range present {
					if openedCache.present[i].name != present[i].name {
						dirChanged = true
						break
					}
				}
			}
			for name := range openedCache.files {
				if _, ok := presentSet[name]; !ok {
					delete(openedCache.files, name)
					dirChanged = true
				}
			}
			if dirChanged {
				openedCache.out = nil
			}
			openedCache.present = present
			openedCache.dirStamp, openedCache.dirSettled = dirSt, dirSettled
		} else {
			dirChanged = true
		}
		openedCache.Unlock()
	}

	if len(present) == 0 {
		return nil
	}

	type openedTask struct {
		name, path string
		stamp      axdir.FileStamp
		settled    bool
		hasCache   bool
		valid      bool
		at         time.Time
		updated    bool
		evict      bool
		missing    bool
	}

	tasks := make([]openedTask, len(present))
	var cachedOut OpenedMap
	openedCache.Lock()
	sameDir := openedCache.dir == d
	if sameDir && !dirChanged {
		cachedOut = openedCache.out
	}
	for i, p := range present {
		t := openedTask{name: p.name, path: p.path}
		if sameDir {
			if e, ok := openedCache.files[p.name]; ok {
				t.stamp, t.settled, t.hasCache, t.valid, t.at = e.stamp, e.settled, true, e.valid, e.at
			}
		}
		tasks[i] = t
	}
	openedCache.Unlock()

	runOne := func(t *openedTask) {
		st, err := axdir.StatPath(t.path)
		if err != nil || st.IsDir {
			t.valid, t.evict = false, true
			t.missing = err != nil && os.IsNotExist(err)
			return
		}
		if t.hasCache && t.settled && st == t.stamp {
			return
		}
		data, err := os.ReadFile(t.path)
		if err != nil {
			t.valid, t.evict = false, true
			t.missing = os.IsNotExist(err)
			return
		}
		at, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
		t.stamp, t.settled, t.valid, t.at, t.updated = st, st.SettledAt(readStart), parseErr == nil, at, true
	}

	if len(tasks) < 64 {
		for i := range tasks {
			runOne(&tasks[i])
		}
	} else {
		var next atomic.Int64
		var wg sync.WaitGroup
		for range min(4, runtime.GOMAXPROCS(0), len(tasks)) {
			wg.Go(func() {
				for i := int(next.Add(1) - 1); i < len(tasks); i = int(next.Add(1) - 1) {
					runOne(&tasks[i])
				}
			})
		}
		wg.Wait()
	}

	anyChange := dirChanged
	validCount := 0
	for i := range tasks {
		if tasks[i].updated || tasks[i].evict {
			anyChange = true
		}
		if tasks[i].valid {
			validCount++
		}
	}
	if !anyChange && cachedOut != nil {
		return cachedOut
	}

	out := make(OpenedMap, validCount)
	for i := range tasks {
		if tasks[i].valid {
			out[tasks[i].name] = tasks[i].at
		}
	}

	openedCache.Lock()
	if openedCache.dir == d && openedCache.gen == snapGen {
		if openedCache.files == nil {
			openedCache.files = make(map[string]openedEntry, len(tasks))
		}
		for i := range tasks {
			t := &tasks[i]
			if t.evict {
				delete(openedCache.files, t.name)
				if t.missing {
					openedCache.dirSettled = false
				}
			} else if t.updated {
				openedCache.files[t.name] = openedEntry{stamp: t.stamp, settled: t.settled, valid: t.valid, at: t.at}
			}
		}
		openedCache.out = out
	}
	openedCache.Unlock()
	return out
}

func (m OpenedMap) At(key string) time.Time {
	if len(m) == 0 {
		return time.Time{}
	}
	var sum [32]byte
	if len(key) <= 128 {
		var keyBuf [128]byte
		n := copy(keyBuf[:], key)
		sum = sha256.Sum256(keyBuf[:n])
	} else {
		sum = sha256.Sum256([]byte(key))
	}
	var hexBuf [64]byte
	hex.Encode(hexBuf[:], sum[:])
	return m[string(hexBuf[:])]
}

func SaveOpened(key string, at time.Time) error {
	finish, err := BeginOpened(key, at)
	if err != nil {
		return err
	}
	return finish(nil)
}

func BeginOpened(key string, at time.Time) (finish func(error) error, err error) {
	if key == "" || at.IsZero() {
		return nil, fmt.Errorf("cannot record opening without a session and timestamp")
	}
	name := openedName(key)
	lock, err := os.OpenFile(filepath.Join(axdir.State("opened-locks"), name), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			lock.Close()
		}
	}()
	if err := axdir.Lock(lock, true); err != nil {
		return nil, err
	}
	path := filepath.Join(axdir.State("opened"), name)
	before, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return nil, readErr
	}
	if err := axdir.WriteFileAtomic(path, []byte(at.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		return nil, err
	}
	invalidateOpened(name)
	return func(launchErr error) error {
		defer lock.Close()
		if launchErr == nil {
			return nil
		}
		var restoreErr error
		if readErr == nil {
			restoreErr = axdir.WriteFileAtomic(path, before, 0600)
		} else {
			restoreErr = os.Remove(path)
		}
		invalidateOpened(name)
		if restoreErr != nil {
			return errors.Join(launchErr, fmt.Errorf("restore last opened: %w", restoreErr))
		}
		return launchErr
	}, nil
}
