//go:build darwin || linux

package broker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/google/uuid"
)

func TestIdentityConfigCacheReuseAndInvalidation(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, "config.toml")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg-cfg"))
	t.Setenv("AX_CONFIG", cfgPath)
	for _, k := range config.StoreEnvironmentKeys() {
		t.Setenv(k, "")
	}

	var loads atomic.Int64
	cache := &identityConfigCache{
		loadFn: func() (config.Config, error) {
			loads.Add(1)
			return config.Load()
		},
	}

	// Nonexistent config reuses default parse without repeated config.Load().
	for range 15 {
		cfg, err := cache.load()
		if err != nil || len(cfg.Harnesses) == 0 {
			t.Fatalf("missing config load: cfg=%+v err=%v", cfg, err)
		}
	}
	if got := loads.Load(); got != 1 {
		t.Fatalf("missing config loads = %d, want 1", got)
	}

	// Creating config invalidates immediately.
	storeA := filepath.Join(home, "store-a")
	storeB := filepath.Join(home, "store-b")
	tomlA := "auto_stores=false\n[[harness]]\nname='codex'\nglob=['" + filepath.Join(storeA, "sessions", "*", "*", "*", "rollout-*.jsonl") + "']\n"
	tomlB := "auto_stores=false\n[[harness]]\nname='codex'\nglob=['" + filepath.Join(storeB, "sessions", "*", "*", "*", "rollout-*.jsonl") + "']\n"
	if len(tomlA) != len(tomlB) {
		t.Fatalf("test fixture expects identical length: %d vs %d", len(tomlA), len(tomlB))
	}
	identityFile(t, cfgPath, tomlA)
	spec := Spec{ID: identityA, Harness: "codex", Format: "codex", Dir: home}
	h := identityHarness(spec, "codex", cache)
	if len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeA) {
		t.Fatalf("created config not observed: %+v", h.Stores)
	}
	if got := loads.Load(); got != 2 {
		t.Fatalf("loads after create = %d, want 2", got)
	}
	for range 15 {
		h = identityHarness(spec, "codex", cache)
		if len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeA) {
			t.Fatalf("cached store mismatch: %+v", h.Stores)
		}
	}
	if got := loads.Load(); got != 2 {
		t.Fatalf("repeated unchanged loads = %d, want 2", got)
	}

	// Same-length in-place edit with restored mtime MUST still invalidate.
	stBefore, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(tomlB), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(cfgPath, stBefore.ModTime(), stBefore.ModTime()); err != nil {
		t.Fatal(err)
	}
	h = identityHarness(spec, "codex", cache)
	if len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeB) {
		t.Fatalf("same-length same-mtime edit served stale store: %+v", h.Stores)
	}
	if got := loads.Load(); got != 3 {
		t.Fatalf("loads after same-length edit = %d, want 3", got)
	}

	// Invalid TOML must invalidate immediately and fail closed without caching errors.
	identityFile(t, cfgPath, "invalid=[")
	if h := identityHarness(spec, "codex", cache); len(h.Stores) != 0 {
		t.Fatalf("invalid config retained stale stores: %+v", h.Stores)
	}
	if _, err := cache.load(); err == nil {
		t.Fatal("expected error for invalid TOML")
	}
	// Restoring previous valid content reloads cleanly because invalid cleared the cache.
	identityFile(t, cfgPath, tomlB)
	h = identityHarness(spec, "codex", cache)
	if len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeB) {
		t.Fatalf("recovery after invalid config failed: %+v", h.Stores)
	}

	// Atomic rename replacement invalidates immediately.
	tmp := filepath.Join(home, "config.tmp")
	identityFile(t, tmp, tomlA)
	if err := os.Rename(tmp, cfgPath); err != nil {
		t.Fatal(err)
	}
	h = identityHarness(spec, "codex", cache)
	if len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeA) {
		t.Fatalf("atomic rename served stale store: %+v", h.Stores)
	}

	// Symlink target swap invalidates immediately.
	targetA := filepath.Join(home, "target-a.toml")
	targetB := filepath.Join(home, "target-b.toml")
	identityFile(t, targetA, tomlA)
	identityFile(t, targetB, tomlB)
	linkPath := filepath.Join(home, "link.toml")
	if err := os.Symlink(targetA, linkPath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", linkPath)
	if h := identityHarness(spec, "codex", cache); len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeA) {
		t.Fatalf("symlink target A not loaded: %+v", h.Stores)
	}
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(targetB, linkPath); err != nil {
		t.Fatal(err)
	}
	if h := identityHarness(spec, "codex", cache); len(h.Stores) != 1 || !strings.HasPrefix(h.Stores[0].Glob, storeB) {
		t.Fatalf("symlink swap served stale store: %+v", h.Stores)
	}

	// Unreadable config fails closed immediately (when non-root).
	if os.Geteuid() != 0 {
		t.Setenv("AX_CONFIG", cfgPath)
		_ = identityHarness(spec, "codex", cache)
		if err := os.Chmod(cfgPath, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(cfgPath, 0600) })
		if h := identityHarness(spec, "codex", cache); len(h.Stores) != 0 {
			t.Fatalf("unreadable config retained stale stores: %+v", h.Stores)
		}
		if err := os.Chmod(cfgPath, 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Removing config invalidates immediately and reloads defaults (no stale custom stores).
	t.Setenv("AX_CONFIG", cfgPath)
	_ = identityHarness(spec, "codex", cache)
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	h = identityHarness(spec, "codex", cache)
	if len(h.Stores) == 0 || strings.HasPrefix(h.Stores[0].Glob, storeA) || strings.HasPrefix(h.Stores[0].Glob, storeB) {
		t.Fatalf("removed config retained stale custom stores: %+v", h.Stores)
	}

	// Store-affecting env changes invalidate immediately, and per-Spec Env
	// filtering does not mutate cached Stores slices.
	envStore := filepath.Join(home, "env-codex")
	t.Setenv("CODEX_HOME", envStore)
	hEnv := identityHarness(spec, "codex", cache)
	if !slices.ContainsFunc(hEnv.Stores, func(st config.Store) bool { return strings.HasPrefix(st.Glob, envStore) }) {
		t.Fatalf("CODEX_HOME env change did not invalidate cache: %+v", hEnv.Stores)
	}
	filteredSpec := spec
	filteredSpec.Env = []string{"CODEX_HOME=" + envStore}
	hFiltered := identityHarness(filteredSpec, "codex", cache)
	if len(hFiltered.Stores) == 0 || len(hFiltered.Stores) >= len(hEnv.Stores) {
		t.Fatalf("filtered stores = %+v, all stores = %+v", hFiltered.Stores, hEnv.Stores)
	}
	hAgain := identityHarness(spec, "codex", cache)
	if len(hAgain.Stores) != len(hEnv.Stores) {
		t.Fatalf("filtering mutated cached Stores slice: got %d, want %d", len(hAgain.Stores), len(hEnv.Stores))
	}

	// Concurrent reads and config edits must stay race-free.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for range 6 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					_ = identityHarness(spec, "codex", cache)
					_ = identityHarness(filteredSpec, "codex", cache)
				}
			}
		})
	}
	for i := range 20 {
		switch i % 3 {
		case 0:
			identityFile(t, cfgPath, tomlA)
		case 1:
			identityFile(t, cfgPath, "invalid=[")
		case 2:
			_ = os.Remove(cfgPath)
		}
	}
	close(stop)
	wg.Wait()
}

func TestSupervisorInfoCoalescingAndLinearizability(t *testing.T) {
	spec := isolate(t)
	spec.Harness, spec.Format, spec.ID = "opencode", "opencode", "ses_launch"
	spec.Argv = []string{"/bin/sh", "-c", `printf ready; exec sleep 15`}
	dir, err := runtimeDir(true)
	if err != nil {
		t.Fatal(err)
	}
	_ = dir

	var leaderPID atomic.Int64
	var exeCalls atomic.Int64
	var gateMu sync.Mutex
	var holdCh chan struct{}
	var inObserve chan struct{}

	info := startSupervised(t, spec, func(pid int) (string, error) {
		leaderPID.Store(int64(pid))
		exeCalls.Add(1)
		gateMu.Lock()
		in, hold := inObserve, holdCh
		gateMu.Unlock()
		if in != nil {
			select {
			case in <- struct{}{}:
			default:
			}
		}
		if hold != nil {
			<-hold
		}
		return live.ProcessExePathErr(pid)
	})
	// Registered after startSupervised so LIFO cleanup releases any paused
	// observe() call before Stop/wait runs.
	t.Cleanup(func() {
		gateMu.Lock()
		if holdCh != nil {
			close(holdCh)
			holdCh = nil
		}
		gateMu.Unlock()
	})

	// 1. Coalescing: block wave 1 inside observe(), queue 8 concurrent Op:"info"
	// probes while s.control is held, then release. All 8 queued probes must
	// share ONE fresh wave 2 observation (so total observe calls increase by 2,
	// not 9).
	probeInfo := func(runID string) (Info, error) {
		rtDir, err := runtimeDir(false)
		if err != nil {
			return Info{}, err
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		c, got, err := connect(ctx, rtDir, request{Op: "info", RunID: runID})
		if err == nil {
			c.Close()
		}
		return got, err
	}

	beforeCalls := exeCalls.Load()
	gateMu.Lock()
	holdCh = make(chan struct{})
	inObserve = make(chan struct{}, 1)
	gateMu.Unlock()

	wave1Done := make(chan error, 1)
	go func() {
		got, err := probeInfo(info.RunID)
		if err == nil && got.ID != info.ID {
			err = errors.New("wrong ID in wave 1")
		}
		wave1Done <- err
	}()
	<-inObserve

	// Waiters arrive while wave 1 holds s.control.
	const waiters = 8
	var wg sync.WaitGroup
	errs := make([]error, waiters)
	for i := range waiters {
		wg.Go(func() {
			got, err := probeInfo(info.RunID)
			if err == nil && got.ID != info.ID {
				err = errors.New("wrong ID in coalesced waiter")
			}
			errs[i] = err
		})
	}
	// Give waiters a brief moment to connect and join the pending batch.
	time.Sleep(40 * time.Millisecond)

	// Unblock wave 1; wave 2 runs once for the waiting batch.
	gateMu.Lock()
	ch := holdCh
	holdCh, inObserve = nil, nil
	gateMu.Unlock()
	close(ch)

	if err := <-wave1Done; err != nil {
		t.Fatalf("wave 1 failed: %v", err)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("waiter %d failed: %v", i, err)
		}
	}
	delta := exeCalls.Load() - beforeCalls
	if delta < 2 || delta > 3 {
		t.Fatalf("expected wave 1 + coalesced wave 2 (~2 calls, <=3), got %d observe calls for %d concurrent info requests", delta, waiters+1)
	}

	// 2. Strict linearizability: revoke identity via native veto AFTER wave 1
	// has entered observe(), then send wave 2 BEFORE wave 1 finishes. Wave 2
	// MUST NOT receive wave 1's pre-veto ID.
	gateMu.Lock()
	holdCh = make(chan struct{})
	inObserve = make(chan struct{}, 1)
	gateMu.Unlock()

	wave1Res := make(chan Info, 1)
	go func() {
		got, _ := probeInfo(info.RunID)
		wave1Res <- got
	}()
	<-inObserve

	// Write opencode veto while wave 1 is paused mid-observe().
	route := axdir.StatePath("opencode-tui", strconv.FormatInt(leaderPID.Load(), 10))
	identityFile(t, route, "")

	wave2Res := make(chan struct {
		info Info
		err  error
	}, 1)
	go func() {
		got, err := probeInfo(info.RunID)
		wave2Res <- struct {
			info Info
			err  error
		}{got, err}
	}()
	time.Sleep(25 * time.Millisecond)

	gateMu.Lock()
	ch = holdCh
	holdCh, inObserve = nil, nil
	gateMu.Unlock()
	close(ch)

	<-wave1Res
	w2 := <-wave2Res
	if !errors.Is(w2.err, errStale) || w2.info.ID != "" || w2.info.RunID != info.RunID {
		t.Fatalf("wave 2 after veto returned stale pre-veto info: info=%+v err=%v", w2.info, w2.err)
	}
	// Census retains the unidentified gap while List filters it out.
	if runs := List(); len(runs) != 0 {
		t.Fatalf("List included unidentified gap: %+v", runs)
	}
	if census := Census(); len(census) != 1 || census[0].RunID != info.RunID || census[0].ID != "" {
		t.Fatalf("Census lost unidentified gap: %+v", census)
	}
	// Wrong RunID is still strictly rejected.
	if _, err := probeInfo(strings.Repeat("0", 32)); !errors.Is(err, errStale) && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("wrong RunID accepted: %v", err)
	}
	// Restore a verified identity so Stop can cleanly terminate the child without waiting for sleep.
	identityFile(t, route, "ses_stop")
	if err := Stop(t.Context(), "ses_stop", info.RunID); err != nil {
		t.Fatalf("Stop after recovery: %v", err)
	}
	// Op:"info" after Stop must never return stale pre-stop state.
	if got, err := probeInfo(info.RunID); err == nil || got.ID != "" {
		t.Fatalf("info after Stop returned live state: info=%+v err=%v", got, err)
	}
}

func TestLookupNoSocketFastPathAndHintCleanup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	missingID := uuid.NewString()

	// Missing runtimeDir returns false cleanly.
	if _, ok := Lookup(missingID); ok {
		t.Fatal("Lookup matched with no runtimeDir")
	}
	dir, err := runtimeDir(true)
	if err != nil {
		t.Fatal(err)
	}
	// Stale hint + non-socket file with .sock suffix: hint is cleaned up and
	// Lookup fast-returns false without dialing non-sockets.
	hint := hintPath(dir, missingID)
	if err := axdir.WriteFileAtomic(hint, []byte(strings.Repeat("a", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(dir, strings.Repeat("b", 32)+".sock")
	if err := os.WriteFile(regular, []byte("not-a-socket"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, ok := Lookup(missingID); ok {
		t.Fatal("Lookup matched without any Unix socket")
	}
	if _, err := os.Lstat(hint); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale hint not discarded on no-socket Lookup: %v", err)
	}
	if data, err := os.ReadFile(regular); err != nil || string(data) != "not-a-socket" {
		t.Fatalf("unrelated regular file damaged: %q, %v", data, err)
	}

	// Legacy unhinted socket is still discovered and warms a route hint.
	legacy := Info{ID: uuid.NewString(), RunID: strings.Repeat("c", 32), Harness: "legacy", PID: os.Getpid()}
	calls := legacySocket(t, legacy.RunID, legacy)
	if got, ok := Lookup(legacy.ID); !ok || got.RunID != legacy.RunID || calls.Load() != 1 {
		t.Fatalf("legacy Lookup = (%+v, %v), calls=%d", got, ok, calls.Load())
	}
	if got, ok := LookupRouted(legacy.ID); !ok || got.RunID != legacy.RunID || calls.Load() != 2 {
		t.Fatalf("warmed legacy LookupRouted = (%+v, %v), calls=%d", got, ok, calls.Load())
	}
}

func BenchmarkIdentityConfigReuse(b *testing.B) {
	home := b.TempDir()
	cfgPath := filepath.Join(home, "config.toml")
	b.Setenv("HOME", home)
	b.Setenv("AX_CONFIG", cfgPath)
	realistic := strings.Join([]string{
		"layout = 'side-by-side'",
		"default_location = 'live'",
		"auto_stores = false",
		"columns = ['harness', 'title', 'dir', 'model', 'age']",
		"[[harness]]",
		"name = 'codex'",
		"glob = ['" + filepath.Join(home, ".codex", "sessions", "*", "*", "*", "rollout-*.jsonl") + "']",
		"[[harness]]",
		"name = 'claude'",
		"glob = ['" + filepath.Join(home, ".claude", "projects", "*", "*.jsonl") + "']",
		"[[harness]]",
		"name = 'pi'",
		"glob = ['" + filepath.Join(home, ".pi", "agent", "sessions", "*", "*.jsonl") + "']",
		"[[host]]",
		"name = 'devbox'",
		"transport = 'ssh devbox'",
		"[server]",
		"listen = '127.0.0.1:7742'",
		"log_level = 'info'",
	}, "\n") + "\n"
	if err := os.WriteFile(cfgPath, []byte(realistic), 0600); err != nil {
		b.Fatal(err)
	}
	spec := Spec{ID: identityA, Harness: "codex", Format: "codex", Dir: home}
	b.Run("Uncached", func(b *testing.B) {
		for b.Loop() {
			if h := identityHarness(spec, "codex", nil); len(h.Stores) == 0 {
				b.Fatal("empty stores")
			}
		}
	})
	b.Run("SupervisorCache", func(b *testing.B) {
		var cache identityConfigCache
		for b.Loop() {
			if h := identityHarness(spec, "codex", &cache); len(h.Stores) == 0 {
				b.Fatal("empty stores")
			}
		}
	})
}

func BenchmarkLookupNoSocket(b *testing.B) {
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	if _, err := runtimeDir(true); err != nil {
		b.Fatal(err)
	}
	id := uuid.NewString()
	for b.Loop() {
		if _, ok := Lookup(id); ok {
			b.Fatal("unexpected match")
		}
	}
}
