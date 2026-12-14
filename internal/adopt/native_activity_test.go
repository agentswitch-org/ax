package adopt

import (
	"fmt"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestNativeActivityEvictsOnlyOldestOverCap(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	nativeActivityStore.Lock()
	nativeActivityStore.loaded = false
	nativeActivityStore.entries = nil
	nativeActivityStore.Unlock()

	base := time.Now().UTC().Add(-time.Hour)
	total := maxNativeActivityEntries + 6
	for i := range total {
		resolveNativeActivity(fmt.Sprintf("pane-%03d", i), fmt.Sprintf("hash-%03d", i), base.Add(time.Duration(i)*time.Second))
	}

	var disk map[string]nativeActivityEntry
	if err := axdir.ReadJSON(axdir.StatePath("pane-activity.json"), &disk); err != nil {
		t.Fatalf("read pane-activity.json: %v", err)
	}
	if len(disk) != maxNativeActivityEntries {
		t.Fatalf("stored entries = %d, want exact cap %d", len(disk), maxNativeActivityEntries)
	}
	for i := range 6 {
		if _, exists := disk[fmt.Sprintf("pane-%03d", i)]; exists {
			t.Fatalf("oldest entry pane-%03d should have been evicted", i)
		}
	}
	for i := 6; i < total; i++ {
		if _, exists := disk[fmt.Sprintf("pane-%03d", i)]; !exists {
			t.Fatalf("recent entry pane-%03d was unexpectedly evicted", i)
		}
	}
}

func TestNativeActivityLockedMergePreservesExternalWriter(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	nativeActivityStore.Lock()
	nativeActivityStore.loaded = false
	nativeActivityStore.entries = nil
	nativeActivityStore.Unlock()

	t0 := time.Now().UTC().Add(-2 * time.Minute)
	resolveNativeActivity("pane-a", "hash-a", t0)

	// Simulate another ax process updating pane-b on disk while our in-memory cache is warm.
	path := axdir.StatePath("pane-activity.json")
	external := map[string]nativeActivityEntry{
		"pane-a": {Hash: "hash-a", ChangedAt: t0},
		"pane-b": {Hash: "hash-b", ChangedAt: t0.Add(10 * time.Second)},
	}
	if err := axdir.WriteJSON(path, external); err != nil {
		t.Fatal(err)
	}

	// Updating pane-c must merge disk under lock and preserve pane-b.
	resolveNativeActivity("pane-c", "hash-c", t0.Add(20*time.Second))

	var disk map[string]nativeActivityEntry
	if err := axdir.ReadJSON(path, &disk); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"pane-a", "pane-b", "pane-c"} {
		if _, ok := disk[k]; !ok {
			t.Fatalf("missing key %q after locked merge: %+v", k, disk)
		}
	}
}
