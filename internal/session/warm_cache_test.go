package session

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/remap"
)

func waitSessionSettle() {
	time.Sleep(axdir.StampSubsecSlack() + 10*time.Millisecond)
}

func TestWarmIndexMatchesColdParity(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	t.Setenv("XDG_STATE_HOME", stateDir)

	claudePrimary := filepath.Join(root, "claude", "projects")
	claudeForeign := filepath.Join(root, "claude-win", "projects")
	codexDir := filepath.Join(root, "codex", "sessions", "2026", "06", "01")
	piDir := filepath.Join(root, "pi", "sessions", "-work")

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := range 20 {
		id := fmt.Sprintf("claude-%03d", i)
		proj := filepath.Join(claudePrimary, fmt.Sprintf("-work-p%02d", i%4))
		if err := os.MkdirAll(proj, 0o755); err != nil {
			t.Fatal(err)
		}
		ts := base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339)
		rec := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/old/work","timestamp":%q,"message":{"role":"user","content":"claude task %d"}}`+"\n", id, ts, i)
		fp := filepath.Join(proj, id+".jsonl")
		if err := os.WriteFile(fp, []byte(rec), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(fp, base.Add(time.Duration(i)*time.Minute), base.Add(time.Duration(i)*time.Minute))
		if i%2 == 0 {
			if err := meta.Save(id, meta.Meta{Name: fmt.Sprintf("named-%d", i), Group: "g1", Labels: []string{"env=test"}}); err != nil {
				t.Fatal(err)
			}
		}
		if i%3 == 0 {
			if err := meta.SaveOpened(id, base.Add(time.Duration(i)*time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Duplicate ID in secondary store (primary must win) + unique secondary session.
	writeClaude(t, filepath.Join(claudeForeign, "-w"), "claude-000", `C:\win\proj`, "foreign dup")
	writeClaude(t, filepath.Join(claudeForeign, "-w"), "claude-win-only", `C:\win\proj`, "foreign only")

	// Codex session.
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexFile := filepath.Join(codexDir, "rollout-2026-06-01T12-00-00-codex-001.jsonl")
	codexBody := `{"type":"session_meta","timestamp":"2026-06-01T12:15:00Z","payload":{"id":"codex-001","cwd":"/old/work"}}` + "\n" +
		`{"type":"response_item","timestamp":"2026-06-01T12:15:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"codex task"}]}}` + "\n"
	if err := os.WriteFile(codexFile, []byte(codexBody), 0o644); err != nil {
		t.Fatal(err)
	}

	// Pi parent + child subagent.
	if err := os.MkdirAll(filepath.Join(piDir, "pi-root", "task", "run-0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "pi-root.jsonl"), []byte(`{"type":"session","id":"pi-root","cwd":"/work","timestamp":"2026-06-01T12:05:00Z"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piDir, "pi-root", "task", "run-0", "session.jsonl"), []byte(`{"type":"session","id":"pi-child","cwd":"/work","timestamp":"2026-06-01T12:06:00Z"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := remap.Add("/old/work", "/new/work"); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{Harnesses: []config.Harness{
		{
			Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
			Stores: []config.Store{
				{Glob: filepath.Join(claudePrimary, "*", "*.jsonl"), Primary: true, Source: "config"},
				{Glob: filepath.Join(claudeForeign, "*", "*.jsonl"), Label: "win", Source: "wsl-auto", Xlate: "win2unix", Root: "/mnt/"},
			},
		},
		{
			Name: "codex", Format: "codex", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
			Glob: config.StringList{filepath.Join(root, "codex", "sessions", "*", "*", "*", "rollout-*.jsonl")},
		},
		{
			Name: "pi", Format: "pi", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
			Stores: []config.Store{
				{Glob: filepath.Join(root, "pi", "sessions", "*", "*.jsonl"), Primary: true},
				{Glob: filepath.Join(root, "pi", "sessions", "*", "*", "*", "run-*", "session.jsonl")},
			},
		},
	}}

	resetIndexCache()
	cold := Index(cfg)
	if len(cold) != 24 {
		t.Fatalf("cold indexed %d sessions, want 24", len(cold))
	}

	// Verify descending Last, ascending ID ordering.
	for i := 1; i < len(cold); i++ {
		if cold[i-1].Last.Before(cold[i].Last) || (cold[i-1].Last.Equal(cold[i].Last) && cold[i-1].ID > cold[i].ID) {
			t.Fatalf("sort order violated at %d: %+v before %+v", i, cold[i-1].Details, cold[i].Details)
		}
	}

	// Settled in-process warm runs must match cold byte-for-byte.
	waitSessionSettle()
	for pass := range 3 {
		warm := Index(cfg)
		if !reflect.DeepEqual(warm, cold) {
			t.Fatalf("warm pass %d diverged from cold", pass)
		}
	}

	// Simulate a fresh process loading the index from disk.
	resetIndexCache()
	for pass := range 2 {
		reloaded := Index(cfg)
		if !reflect.DeepEqual(reloaded, cold) {
			t.Fatalf("disk-cache reload pass %d diverged from cold", pass)
		}
	}
}

func TestWarmIndexDetectsAllMutations(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	projRoot := filepath.Join(root, "projects")
	projA := filepath.Join(projRoot, "-work-a")
	if err := os.MkdirAll(projA, 0o755); err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeFile := func(dir, id, title string, mt time.Time) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		fp := filepath.Join(dir, id+".jsonl")
		body := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":"/work","timestamp":%q,"message":{"role":"user","content":%q}}`+"\n", id, mt.Format(time.RFC3339), title)
		if err := os.WriteFile(fp, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(fp, mt, mt); err != nil {
			t.Fatal(err)
		}
		return fp
	}

	fp1 := writeFile(projA, "s1", "title-AAA", base)
	_ = writeFile(projA, "s2", "title-BBB", base.Add(time.Minute))
	if err := meta.Save("s1", meta.Meta{Name: "m1"}); err != nil {
		t.Fatal(err)
	}
	openedT1 := base.Add(10 * time.Minute)
	if err := meta.SaveOpened("s1", openedT1); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{Harnesses: []config.Harness{{
		Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
		Glob: config.StringList{filepath.Join(projRoot, "*", "*.jsonl")},
	}}}

	resetIndexCache()
	_ = Index(cfg)
	waitSessionSettle()
	warm := Index(cfg)
	if s1 := findByID(warm, "s1"); s1 == nil || s1.Title != "title-AAA" || s1.Name != "m1" || !s1.LastOpened.Equal(openedT1) {
		t.Fatalf("warm baseline s1 = %+v", s1)
	}

	// 1. Same-size transcript rewrite with os.Chtimes restored to identical mtime.
	writeFile(projA, "s1", "title-ZZZ", base)
	warm = Index(cfg)
	if s1 := findByID(warm, "s1"); s1 == nil || s1.Title != "title-ZZZ" {
		t.Fatalf("same-size same-mtime transcript edit missed: %+v", s1)
	}

	// A fresh process must compare the original stamp, not today's settled
	// mtime and size, when it reads an entry written by another process.
	waitSessionSettle()
	_ = Index(cfg)
	writeFile(projA, "s1", "title-YYY", base)
	waitSessionSettle()
	resetIndexCache()
	if s1 := findByID(Index(cfg), "s1"); s1 == nil || s1.Title != "title-YYY" {
		t.Fatalf("same-size same-mtime edit missed on disk reload: %+v", s1)
	}

	// 2. Append to transcript (incremental parse).
	waitSessionSettle()
	_ = Index(cfg)
	f, err := os.OpenFile(fp1, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	appendLine := `{"type":"assistant","sessionId":"s1","timestamp":"2026-06-01T12:05:00Z","message":{"id":"msg-1","role":"assistant","model":"claude-opus-4-8","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":50,"output_tokens":20}}}` + "\n"
	if _, err := f.WriteString(appendLine); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	warm = Index(cfg)
	if s1 := findByID(warm, "s1"); s1 == nil || s1.InTok != 50 || s1.OutTok != 20 {
		t.Fatalf("incremental append missed: %+v", s1)
	}

	// 3. New file in existing dir AND new file in brand-new subdir.
	waitSessionSettle()
	_ = Index(cfg)
	_ = writeFile(projA, "s3", "title-CCC", base.Add(2*time.Minute))
	projB := filepath.Join(projRoot, "-work-b")
	_ = writeFile(projB, "s4", "title-DDD", base.Add(3*time.Minute))
	warm = Index(cfg)
	if len(warm) != 4 || findByID(warm, "s3") == nil || findByID(warm, "s4") == nil {
		t.Fatalf("new files/subdirs missed by warm glob: len=%d", len(warm))
	}

	// 4. Delete single file AND delete entire subdir.
	waitSessionSettle()
	_ = Index(cfg)
	if err := os.Remove(filepath.Join(projA, "s2.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(projB); err != nil {
		t.Fatal(err)
	}
	warm = Index(cfg)
	if len(warm) != 2 || findByID(warm, "s2") != nil || findByID(warm, "s4") != nil {
		t.Fatalf("deleted file/subdir still indexed: %+v", warm)
	}
	if cached := loadIndexCache(); len(cached) != 2 {
		t.Fatalf("deleted files not pruned from index cache: len=%d", len(cached))
	}

	// 5. Update metadata + opened timestamp while warm.
	waitSessionSettle()
	_ = Index(cfg)
	if err := meta.Save("s1", meta.Meta{Name: "m1-updated"}); err != nil {
		t.Fatal(err)
	}
	openedT2 := base.Add(20 * time.Minute)
	if err := meta.SaveOpened("s1", openedT2); err != nil {
		t.Fatal(err)
	}
	warm = Index(cfg)
	if s1 := findByID(warm, "s1"); s1 == nil || s1.Name != "m1-updated" || !s1.LastOpened.Equal(openedT2) {
		t.Fatalf("warm meta/opened update missed: %+v", s1)
	}
}

func TestConcurrentStoresIndexRace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))

	storeA := filepath.Join(root, "storeA", "-proj")
	storeB := filepath.Join(root, "storeB", "-proj")
	for i := range 10 {
		writeClaude(t, storeA, fmt.Sprintf("a-%d", i), "/a", fmt.Sprintf("title a %d", i))
		writeClaude(t, storeB, fmt.Sprintf("b-%d", i), "/b", fmt.Sprintf("title b %d", i))
	}

	cfgA := config.Config{Harnesses: []config.Harness{{
		Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
		Glob: config.StringList{filepath.Join(root, "storeA", "*", "*.jsonl")},
	}}}
	cfgB := config.Config{Harnesses: []config.Harness{{
		Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
		Glob: config.StringList{filepath.Join(root, "storeB", "*", "*.jsonl")},
	}}}
	cfgBoth := config.Config{Harnesses: []config.Harness{{
		Name: "claude", Format: "claude", IDRe: `/(?P<id>[^/]+)\.jsonl$`,
		Glob: config.StringList{
			filepath.Join(root, "storeA", "*", "*.jsonl"),
			filepath.Join(root, "storeB", "*", "*.jsonl"),
		},
	}}}

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			for i := range 15 {
				switch (g + i) % 4 {
				case 0:
					_ = Index(cfgA)
				case 1:
					_ = Index(cfgB)
				case 2:
					_ = Index(cfgBoth)
				case 3:
					id := fmt.Sprintf("a-%d", i%10)
					_ = meta.Save(id, meta.Meta{Name: fmt.Sprintf("concurrent-%d-%d", g, i)})
					_ = meta.SaveOpened(id, time.Now().UTC())
				}
			}
		})
	}
	wg.Wait()
}

func BenchmarkIndexWarm500WithOpened(b *testing.B) {
	cfg := buildSynthSet(b, 500)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 500 {
		id := fmt.Sprintf("sess-%06d-aaaa-bbbb-cccc-000000000000", i)
		_ = meta.SaveOpened(id, base.Add(time.Duration(i)*time.Second))
	}
	_ = Index(cfg)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Index(cfg)
	}
}
