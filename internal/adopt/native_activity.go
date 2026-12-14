package adopt

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

type nativeActivityEntry struct {
	Hash      string    `json:"hash"`
	ChangedAt time.Time `json:"changed_at"`
}

var nativeActivityStore = struct {
	sync.Mutex
	path    string
	loaded  bool
	entries map[string]nativeActivityEntry
}{}

func hashVisibleScreen(text string) string {
	// Normalize trailing whitespace per line and blank edges so cosmetic padding
	// differences from pane width redraws don't register as conversation activity.
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	norm := strings.TrimSpace(strings.Join(lines, "\n"))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}

const maxNativeActivityEntries = 256

// resolveNativeActivity returns the last time visible screen content actually
// changed for an unlinked native pane. Raw PTY mtime (outputAt) bumps on every
// cursor blink, status tick, or idle TUI redraw; hashing the visible screen
// prevents idle panes (e.g. a waiting/unsubscribed TUI) from perpetually
// showing "Updated: now".
func resolveNativeActivity(paneKey, screenHash string, outputAt time.Time) time.Time {
	if paneKey == "" || screenHash == "" {
		return outputAt
	}
	path := axdir.StatePath("pane-activity.json")

	nativeActivityStore.Lock()
	defer nativeActivityStore.Unlock()
	if !nativeActivityStore.loaded || nativeActivityStore.path != path {
		nativeActivityStore.entries = map[string]nativeActivityEntry{}
		nativeActivityStore.path = path
		nativeActivityStore.loaded = true
		var disk map[string]nativeActivityEntry
		if path != "" && axdir.ReadJSON(path, &disk) == nil && disk != nil {
			nativeActivityStore.entries = disk
		}
	}

	prev, ok := nativeActivityStore.entries[paneKey]
	if ok && prev.Hash == screenHash && !prev.ChangedAt.IsZero() {
		return prev.ChangedAt
	}

	changedAt := cmp.Or(outputAt, time.Now().UTC())
	updated := nativeActivityEntry{
		Hash:      screenHash,
		ChangedAt: changedAt,
	}
	if path == "" {
		nativeActivityStore.entries[paneKey] = updated
		pruneNativeActivityMap(nativeActivityStore.entries, paneKey)
		return changedAt
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	if err := axdir.WithLock(path+".lock", func() error {
		merged := map[string]nativeActivityEntry{}
		var disk map[string]nativeActivityEntry
		if axdir.ReadJSON(path, &disk) == nil && disk != nil {
			for k, v := range disk {
				merged[k] = v
			}
		}
		for k, v := range nativeActivityStore.entries {
			if cur, exists := merged[k]; !exists || v.ChangedAt.After(cur.ChangedAt) {
				merged[k] = v
			}
		}
		if cur, exists := merged[paneKey]; exists && cur.Hash == screenHash && !cur.ChangedAt.IsZero() {
			changedAt = cur.ChangedAt
		} else {
			merged[paneKey] = updated
		}
		pruneNativeActivityMap(merged, paneKey)
		nativeActivityStore.entries = merged
		return axdir.WriteJSON(path, merged)
	}); err != nil {
		// Fall back to in-memory cache if state dir isn't writable.
		nativeActivityStore.entries[paneKey] = updated
		pruneNativeActivityMap(nativeActivityStore.entries, paneKey)
	}
	return changedAt
}

func pruneNativeActivityMap(entries map[string]nativeActivityEntry, keepKey string) {
	if len(entries) <= maxNativeActivityEntries {
		return
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for k, v := range entries {
		if k != keepKey && v.ChangedAt.Before(cutoff) {
			delete(entries, k)
		}
	}
	if len(entries) <= maxNativeActivityEntries {
		return
	}
	type item struct {
		key string
		at  time.Time
	}
	items := make([]item, 0, len(entries))
	for k, v := range entries {
		if k == keepKey {
			continue
		}
		items = append(items, item{key: k, at: v.ChangedAt})
	}
	slices.SortFunc(items, func(a, b item) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})
	excess := len(entries) - maxNativeActivityEntries
	for i := 0; i < excess && i < len(items); i++ {
		delete(entries, items[i].key)
	}
}
