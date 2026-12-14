package adopt

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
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
	if len(nativeActivityStore.entries) >= 256 {
		pruneNativeActivityLocked()
	}
	nativeActivityStore.entries[paneKey] = nativeActivityEntry{
		Hash:      screenHash,
		ChangedAt: changedAt,
	}
	if path != "" {
		_ = axdir.WriteJSON(path, nativeActivityStore.entries)
	}
	return changedAt
}

func pruneNativeActivityLocked() {
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	for k, v := range nativeActivityStore.entries {
		if v.ChangedAt.Before(cutoff) {
			delete(nativeActivityStore.entries, k)
		}
	}
	if len(nativeActivityStore.entries) < 256 {
		return
	}
	type item struct {
		key string
		at  time.Time
	}
	items := make([]item, 0, len(nativeActivityStore.entries))
	for k, v := range nativeActivityStore.entries {
		items = append(items, item{key: k, at: v.ChangedAt})
	}
	slices.SortFunc(items, func(a, b item) int {
		return a.at.Compare(b.at)
	})
	evict := len(items) / 2
	for i := 0; i < evict; i++ {
		delete(nativeActivityStore.entries, items[i].key)
	}
}
