package meta

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func openedName(key string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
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

func LoadAllOpened() OpenedMap {
	d := axdir.StatePath("opened")
	entries, err := os.ReadDir(d)
	if err != nil || len(entries) == 0 {
		return nil
	}
	out := make(OpenedMap, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(d, e.Name()))
		if err != nil {
			continue
		}
		if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data))); err == nil {
			out[e.Name()] = at
		}
	}
	return out
}

func (m OpenedMap) At(key string) time.Time {
	if len(m) == 0 {
		return time.Time{}
	}
	return m[openedName(key)]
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
		if restoreErr != nil {
			return errors.Join(launchErr, fmt.Errorf("restore last opened: %w", restoreErr))
		}
		return launchErr
	}, nil
}
