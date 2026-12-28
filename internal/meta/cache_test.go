package meta

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func waitForSettle() {
	time.Sleep(axdir.StampSubsecSlack() + 10*time.Millisecond)
}

func TestMetaCacheLifecycleAndInPlaceEdits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	invalidateLoadAll()

	// Absent metadata directory.
	if got := LoadAll(); len(got) != 0 {
		t.Fatalf("absent dir LoadAll = %+v, want empty", got)
	}
	if got := LoadForIDs([]string{"s1", "s2"}); len(got) != 0 {
		t.Fatalf("absent dir LoadForIDs = %+v, want empty", got)
	}
	visited := 0
	VisitForIDs([]string{"s1"}, func(int, Meta) { visited++ })
	if visited != 0 {
		t.Fatalf("absent dir VisitForIDs visited %d, want 0", visited)
	}

	// Create metadata files, wait to settle, warm both LoadForIDs and LoadAll.
	if err := Save("s1", Meta{Name: "alpha", Group: "g1"}); err != nil {
		t.Fatal(err)
	}
	if err := Save("s2", Meta{Name: "bravo", Group: "g2"}); err != nil {
		t.Fatal(err)
	}
	waitForSettle()

	if got := LoadAll(); len(got) != 2 || got["s1"].Name != "alpha" || got["s2"].Name != "bravo" {
		t.Fatalf("warm LoadAll = %+v", got)
	}
	if got := LoadForIDs([]string{"s1", "missing", "s1", "../bad"}); len(got) != 1 || got["s1"].Name != "alpha" {
		t.Fatalf("warm LoadForIDs = %+v", got)
	}

	// VisitForIDs should visit duplicate indices and skip empty/missing IDs.
	ids := []string{"s1", "", "missing", "s2", "s1"}
	seen := map[int]string{}
	VisitForIDs(ids, func(i int, m Meta) { seen[i] = m.Name })
	if len(seen) != 3 || seen[0] != "alpha" || seen[3] != "bravo" || seen[4] != "alpha" {
		t.Fatalf("VisitForIDs = %+v", seen)
	}

	// Same-size in-place edit with os.Chtimes reset to the exact old mtime.
	// Directory mtime does NOT change; file size and mtime do NOT change; ctime DOES change.
	p1 := readPath("s1")
	infoBefore, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	oldBytes, err := os.ReadFile(p1)
	if err != nil {
		t.Fatal(err)
	}
	waitForSettle()
	// Prime warm settled cache on oldBytes.
	_ = LoadAll()
	_ = LoadForIDs([]string{"s1"})

	// Replace "alpha" -> "omega" (exact same byte length!) in place and restore old mtime.
	edited := []byte(fmt.Sprintf("%s", oldBytes))
	for i := 0; i+5 <= len(edited); i++ {
		if string(edited[i:i+5]) == "alpha" {
			copy(edited[i:i+5], "omega")
			break
		}
	}
	if len(edited) != len(oldBytes) {
		t.Fatalf("fixture length mismatch: %d vs %d", len(edited), len(oldBytes))
	}
	if err := os.WriteFile(p1, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p1, infoBefore.ModTime(), infoBefore.ModTime()); err != nil {
		t.Fatal(err)
	}

	// LoadForIDs must see "omega", AND subsequent LoadAll must NOT serve stale "alpha".
	if got := LoadForIDs([]string{"s1"}); got["s1"].Name != "omega" {
		t.Fatalf("same-size same-mtime in-place edit missed by LoadForIDs: %+v", got)
	}
	if got := LoadAll(); got["s1"].Name != "omega" {
		t.Fatalf("LoadAll served stale cache after LoadForIDs saw in-place edit: %+v", got)
	}

	// External file creation (bypassing meta.Save).
	if err := os.WriteFile(readPath("s3"), []byte(`{"name":"charlie"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadForIDs([]string{"s3"}); got["s3"].Name != "charlie" {
		t.Fatalf("external add missed by LoadForIDs: %+v", got)
	}
	if got := LoadAll(); len(got) != 3 || got["s3"].Name != "charlie" {
		t.Fatalf("external add missed by LoadAll: %+v", got)
	}

	// External file deletion + directory deletion + recreation.
	for _, id := range []string{"s1", "s2", "s3"} {
		if err := os.Remove(readPath(id)); err != nil {
			t.Fatal(err)
		}
	}
	if got := LoadForIDs([]string{"s1", "s2", "s3"}); len(got) != 0 {
		t.Fatalf("deleted files still returned by LoadForIDs: %+v", got)
	}
	if got := LoadAll(); len(got) != 0 {
		t.Fatalf("deleted files still returned by LoadAll: %+v", got)
	}
	if err := os.RemoveAll(readDir()); err != nil {
		t.Fatal(err)
	}
	if got := LoadAll(); len(got) != 0 {
		t.Fatalf("removed dir still returned: %+v", got)
	}
	if err := Save("reborn", Meta{Name: "phoenix"}); err != nil {
		t.Fatal(err)
	}
	if got := LoadForIDs([]string{"reborn"}); got["reborn"].Name != "phoenix" {
		t.Fatalf("recreated dir missed: %+v", got)
	}
}

func TestMetaCacheCorruptAndUnreadableRecovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	invalidateLoadAll()

	if err := Save("good", Meta{Name: "kept", Archived: true, Labels: []string{"k=v"}}); err != nil {
		t.Fatal(err)
	}
	waitForSettle()
	if got := LoadForIDs([]string{"good"}); got["good"].Name != "kept" {
		t.Fatalf("initial LoadForIDs = %+v", got)
	}

	// Corrupt good.json in place -> LoadForIDs and VisitForIDs must NOT return stale cached Meta.
	if err := os.WriteFile(readPath("good"), []byte(`{"name":`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadForIDs([]string{"good"}); len(got) != 0 {
		t.Fatalf("corrupt LoadForIDs returned stale Meta: %+v", got)
	}
	visited := 0
	VisitForIDs([]string{"good"}, func(int, Meta) { visited++ })
	if visited != 0 {
		t.Fatalf("corrupt VisitForIDs returned stale Meta (%d calls)", visited)
	}

	// Fixing good.json must recover immediately.
	if err := os.WriteFile(readPath("good"), []byte(`{"name":"healed"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadForIDs([]string{"good"}); got["good"].Name != "healed" || got["good"].Archived {
		t.Fatalf("healed file not picked up by LoadForIDs: %+v", got)
	}
	if got := LoadAll(); got["good"].Name != "healed" {
		t.Fatalf("healed file not picked up by LoadAll: %+v", got)
	}

	waitForSettle()
	_ = LoadAll()
	withUnreadableFile(t, readPath("good"), func() {
		if _, err := os.ReadFile(readPath("good")); err == nil {
			t.Fatal("metadata fixture is still readable")
		}
		if got := Load("good"); got.Name != "" {
			t.Fatalf("unreadable file returned stale Meta: %+v", got)
		}
		if got := LoadAll(); len(got) != 0 {
			t.Fatalf("unreadable file returned stale LoadAll: %+v", got)
		}
	})
	if got := LoadForIDs([]string{"good"}); got["good"].Name != "healed" {
		t.Fatalf("recovered file missing: %+v", got)
	}
	withUnreadableFile(t, readPath("good"), func() {
		if got := LoadForIDs([]string{"good"}); len(got) != 0 {
			t.Fatalf("unreadable file returned stale Meta: %+v", got)
		}
	})
	if err := os.WriteFile(readPath("good"), []byte(`{"name":"readable-again"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadForIDs([]string{"good"}); got["good"].Name != "readable-again" {
		t.Fatalf("restored permissions not picked up: %+v", got)
	}

	// Deleting a previously corrupt file must remove it completely.
	if err := os.WriteFile(readPath("good"), []byte(`null`), 0600); err != nil {
		t.Fatal(err)
	}
	_ = LoadForIDs([]string{"good"})
	if err := os.Remove(readPath("good")); err != nil {
		t.Fatal(err)
	}
	if got := LoadForIDs([]string{"good"}); len(got) != 0 {
		t.Fatalf("deleted file resurrected cached Meta: %+v", got)
	}
}

func TestMetaHelperProcess(t *testing.T) {
	action := os.Getenv("AX_META_HELPER_ACTION")
	if action == "" {
		return
	}
	id := os.Getenv("AX_META_HELPER_ID")
	name := os.Getenv("AX_META_HELPER_NAME")
	switch action {
	case "save":
		if err := Save(id, Meta{Name: name}); err != nil {
			t.Fatal(err)
		}
	case "remove":
		if err := os.Remove(readPath(id)); err != nil {
			t.Fatal(err)
		}
	case "opened":
		at, err := time.Parse(time.RFC3339Nano, name)
		if err != nil {
			t.Fatal(err)
		}
		if err := SaveOpened(id, at); err != nil {
			t.Fatal(err)
		}
	}
}

func runMetaHelper(t *testing.T, action, id, val string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMetaHelperProcess$")
	cmd.Env = append(os.Environ(),
		"AX_META_HELPER_ACTION="+action,
		"AX_META_HELPER_ID="+id,
		"AX_META_HELPER_NAME="+val,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper %s failed: %v\n%s", action, err, out)
	}
}

func TestMetaCrossProcessEdits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	invalidateLoadAll()

	if err := Save("s1", Meta{Name: "v1"}); err != nil {
		t.Fatal(err)
	}
	waitForSettle()
	if got := LoadForIDs([]string{"s1"}); got["s1"].Name != "v1" {
		t.Fatalf("warm s1 = %+v", got)
	}
	if got := LoadAll(); got["s1"].Name != "v1" {
		t.Fatalf("warm LoadAll = %+v", got)
	}

	runMetaHelper(t, "save", "s1", "v2-cross-process")
	runMetaHelper(t, "save", "s2", "new-cross-process")

	if got := LoadForIDs([]string{"s1", "s2"}); got["s1"].Name != "v2-cross-process" || got["s2"].Name != "new-cross-process" {
		t.Fatalf("cross-process edits missed by LoadForIDs: %+v", got)
	}
	if got := LoadAll(); len(got) != 2 || got["s1"].Name != "v2-cross-process" || got["s2"].Name != "new-cross-process" {
		t.Fatalf("cross-process edits missed by LoadAll: %+v", got)
	}

	waitForSettle()
	_ = LoadAll()
	runMetaHelper(t, "remove", "s2", "")
	if got := LoadForIDs([]string{"s1", "s2"}); len(got) != 1 || got["s1"].Name != "v2-cross-process" {
		t.Fatalf("cross-process remove missed by LoadForIDs: %+v", got)
	}
	if got := LoadAll(); len(got) != 1 || got["s1"].Name != "v2-cross-process" {
		t.Fatalf("cross-process remove missed by LoadAll: %+v", got)
	}
}

func TestOpenedCacheLifecycleCrossProcessAndCorrupt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	if got := LoadAllOpened(); got != nil {
		t.Fatalf("absent opened dir = %+v, want nil", got)
	}

	t1 := time.Date(2026, 2, 1, 10, 0, 0, 123456789, time.UTC)
	t2 := time.Date(2026, 2, 1, 11, 0, 0, 987654321, time.UTC)
	longKey := "remote-host/" + string(make([]byte, 150))
	for i := range longKey {
		if longKey[i] == 0 {
			longKey = longKey[:i] + "x" + longKey[i+1:]
		}
	}
	if err := SaveOpened("chat", t1); err != nil {
		t.Fatal(err)
	}
	if err := SaveOpened(longKey, t2); err != nil {
		t.Fatal(err)
	}
	waitForSettle()

	m := LoadAllOpened()
	if !m.At("chat").Equal(t1) || !m.At(longKey).Equal(t2) || !m.At("missing").IsZero() {
		t.Fatalf("warm opened map mismatch: chat=%v long=%v", m.At("chat"), m.At(longKey))
	}

	// Verify zero-alloc OpenedMap.At for normal keys.
	if allocs := testing.AllocsPerRun(100, func() { _ = m.At("chat") }); allocs != 0 {
		t.Fatalf("OpenedMap.At allocated %.1f times/op, want 0", allocs)
	}

	// Same-size in-place edit with restored mtime.
	chatPath := filepath.Join(axdir.StatePath("opened"), openedName("chat"))
	infoBefore, err := os.Stat(chatPath)
	if err != nil {
		t.Fatal(err)
	}
	t1Alt := time.Date(2026, 2, 1, 10, 0, 1, 123456789, time.UTC)
	if err := os.WriteFile(chatPath, []byte(t1Alt.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(chatPath, infoBefore.ModTime(), infoBefore.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := LoadAllOpened().At("chat"); !got.Equal(t1Alt) {
		t.Fatalf("same-size same-mtime opened edit missed: got %v, want %v", got, t1Alt)
	}

	// Cross-process SaveOpened.
	waitForSettle()
	_ = LoadAllOpened()
	t3 := time.Date(2026, 3, 1, 12, 30, 0, 0, time.UTC)
	runMetaHelper(t, "opened", "chat", t3.Format(time.RFC3339Nano))
	if got := LoadAllOpened().At("chat"); !got.Equal(t3) {
		t.Fatalf("cross-process SaveOpened missed: got %v, want %v", got, t3)
	}

	// Corrupt then recover.
	if err := os.WriteFile(chatPath, []byte("not-a-timestamp"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadAllOpened().At("chat"); !got.IsZero() {
		t.Fatalf("corrupt opened file returned %v, want zero", got)
	}
	if err := os.WriteFile(chatPath, []byte(t3.Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
	if got := LoadAllOpened().At("chat"); !got.Equal(t3) {
		t.Fatalf("healed opened file returned %v, want %v", got, t3)
	}

	waitForSettle()
	_ = LoadAllOpened()
	withUnreadableFile(t, chatPath, func() {
		if _, err := os.ReadFile(chatPath); err == nil {
			t.Fatal("opened fixture is still readable")
		}
		if got := LoadAllOpened().At("chat"); !got.IsZero() {
			t.Fatalf("unreadable opened file served stale %v", got)
		}
	})
	if got := LoadAllOpened().At("chat"); !got.Equal(t3) {
		t.Fatalf("restored opened file returned %v, want %v", got, t3)
	}

	// BeginOpened + rollback invalidates cache.
	finish, err := BeginOpened("chat", t3.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got := LoadAllOpened().At("chat"); !got.Equal(t3.Add(time.Hour)) {
		_ = finish(nil)
		t.Fatalf("BeginOpened not reflected: %v", got)
	}
	_ = finish(fmt.Errorf("launch failed"))
	if got := LoadAllOpened().At("chat"); !got.Equal(t3) {
		t.Fatalf("BeginOpened rollback not reflected: got %v, want %v", got, t3)
	}

	// Delete all opened files.
	if err := os.Remove(chatPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(axdir.StatePath("opened"), openedName(longKey))); err != nil {
		t.Fatal(err)
	}
	if got := LoadAllOpened(); len(got) != 0 {
		t.Fatalf("after removing all opened files: %+v", got)
	}
}

func TestMetaAndOpenedConcurrentAccess(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	invalidateLoadAll()

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			for i := range 25 {
				id := fmt.Sprintf("sess-%d", (g*7+i)%10)
				switch (g + i) % 5 {
				case 0:
					_ = Save(id, Meta{Name: fmt.Sprintf("n-%d-%d", g, i)})
				case 1:
					_ = Update(id, func(m *Meta) { m.Group = fmt.Sprintf("g-%d", i) })
				case 2:
					_ = LoadAll()
				case 3:
					_ = LoadForIDs([]string{id, "sess-0", "missing"})
				case 4:
					VisitForIDs([]string{id, "sess-1"}, func(int, Meta) {})
				}
				if i%2 == 0 {
					_ = SaveOpened(id, time.Now().UTC())
				} else {
					_ = LoadAllOpened().At(id)
				}
			}
		})
	}
	wg.Wait()
}
