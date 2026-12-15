package axdir

import (
	"os"
	"strings"
	"sync"

	"github.com/google/uuid"
)

var (
	nodeIDMu        sync.Mutex
	cachedNodePath  string
	cachedNodeValue string
)

// ValidNodeID reports whether id is a safe single-line AX node identifier.
func ValidNodeID(id string) bool {
	id = strings.TrimSpace(id)
	return id != "" && len(id) <= 128 && !strings.ContainsAny(id, " \t\r\n/\\\x00")
}

// LoadOrCreateNodeID returns a stable unique identifier for this AX host.
// An explicit override (from config.toml `node_id`) takes precedence when valid.
// Otherwise, AX persists a generated UUID at $XDG_STATE_HOME/ax/node-id (0600)
// using an advisory lock so concurrent invocations observe the same ID.
func LoadOrCreateNodeID(override string) string {
	if override = strings.TrimSpace(override); ValidNodeID(override) {
		return override
	}
	path := StatePath("node-id")
	nodeIDMu.Lock()
	defer nodeIDMu.Unlock()
	if cachedNodePath == path && ValidNodeID(cachedNodeValue) {
		return cachedNodeValue
	}
	if raw, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(raw)); ValidNodeID(id) {
			cachedNodePath, cachedNodeValue = path, id
			return id
		}
	}
	id := uuid.NewString()
	_ = State()
	lockPath := StatePath("node-id.lock")
	_ = WithLock(lockPath, func() error {
		if raw, err := os.ReadFile(path); err == nil {
			if existing := strings.TrimSpace(string(raw)); ValidNodeID(existing) {
				id = existing
				return nil
			}
		}
		return WriteFileAtomic(path, []byte(id+"\n"), 0o600)
	})
	cachedNodePath, cachedNodeValue = path, id
	return id
}
