//go:build darwin || linux

package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func testBrokerRuntimeDir(t testing.TB) string {
	t.Helper()
	root, err := filepath.Abs(axdir.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(root))
	dir := fmt.Sprintf("/tmp/ax-%d-%x", os.Geteuid(), sum[:12])
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func startFakeSupervisorSocket(t testing.TB, dir, runID string, info broker.Info, errMsg string) *atomic.Int64 {
	t.Helper()
	sock := filepath.Join(dir, runID+".sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: sock})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			calls.Add(1)
			var hdr [4]byte
			if _, err := io.ReadFull(c, hdr[:]); err == nil {
				n := binary.BigEndian.Uint32(hdr[:])
				req := make([]byte, n)
				if _, err := io.ReadFull(c, req); err == nil {
					rep, _ := json.Marshal(struct {
						Info  broker.Info
						Error string
					}{Info: info, Error: errMsg})
					binary.BigEndian.PutUint32(hdr[:], uint32(len(rep)))
					_, _ = c.Write(hdr[:])
					_, _ = c.Write(rep)
				}
			}
			c.Close()
		}
	}()
	t.Cleanup(func() {
		l.Close()
		<-done
		_ = os.Remove(sock)
	})
	return &calls
}

func startPrivateTmux(t testing.TB) (mux.Multiplexer, string) {
	t.Helper()
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux unavailable")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-fast-tmux-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "tmux.sock")
	cmd := exec.Command(bin, "-S", sock, "-f", "/dev/null", "new-session", "-d", "-s", "work", "-n", "shell", "/bin/sleep 30")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start private tmux: %v (%s)", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command(bin, "-S", sock, "kill-server").Run()
	})
	out, err := exec.Command(bin, "-S", sock, "display-message", "-p", "#{pid},#{session_id},#{pane_id}").Output()
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ",")
	if len(parts) != 3 {
		t.Fatalf("unexpected tmux display-message: %q", out)
	}
	sid := strings.TrimPrefix(parts[1], "$")
	t.Setenv("TMUX", fmt.Sprintf("%s,%s,%s", sock, parts[0], sid))
	t.Setenv("TMUX_PANE", parts[2])
	t.Setenv("AX_ORIGIN_TMUX_PANE", "")
	return mux.New("tmux"), sock
}

func TestIndexCatalogAndRefreshShareSingleBrokerCensus(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "cfg"))
	cfgPath := filepath.Join(home, "ax.toml")
	t.Setenv("AX_CONFIG", cfgPath)

	m, _ := startPrivateTmux(t)
	rtDir := testBrokerRuntimeDir(t)

	// 1. Legacy/unknown identified supervisor socket.
	legacyID := uuid.NewString()
	legacyRun := strings.Repeat("a", 32)
	legacyCalls := startFakeSupervisorSocket(t, rtDir, legacyRun, broker.Info{
		ID:      legacyID,
		RunID:   legacyRun,
		Harness: "legacy",
		PID:     os.Getpid(),
		Dir:     home,
	}, "")

	// 2. Unidentified gap supervisor socket (ID == "", errStale).
	gapRun := strings.Repeat("b", 32)
	gapCalls := startFakeSupervisorSocket(t, rtDir, gapRun, broker.Info{
		ID:      "",
		RunID:   gapRun,
		Harness: "codex",
		PID:     os.Getpid(),
		Dir:     home,
	}, "managed Session identity or generation changed")

	// Build cfg in memory, then poison AX_CONFIG with invalid TOML to prove
	// IndexCatalog / Discover / Project / Targets / RefreshCatalogWithMux use
	// the request-scoped cfg and never fall back to config.Load().
	cfg := config.Default()
	cfg.Harnesses = append(cfg.Harnesses, config.Harness{
		Name:   "mycodex",
		Format: "codex",
		Launch: "mycodex",
		Resume: "mycodex resume {id}",
	})
	if err := os.WriteFile(cfgPath, []byte("invalid=["), 0600); err != nil {
		t.Fatal(err)
	}

	cat := IndexCatalog(cfg, m)
	if cat.InventoryErr != nil || cat.Inventory == nil || len(cat.Inventory.Panes) == 0 {
		t.Fatalf("IndexCatalog inventory failed under poisoned AX_CONFIG: inv=%+v err=%v", cat.Inventory, cat.InventoryErr)
	}
	if legacyCalls.Load() != 1 || gapCalls.Load() != 1 {
		t.Fatalf("IndexCatalog must share one broker.Census wave: legacy=%d gap=%d, want 1 each", legacyCalls.Load(), gapCalls.Load())
	}

	var sawLegacy, sawGap bool
	for _, s := range cat.Sessions {
		if s.ID == legacyID && s.Managed && s.ManagedRunID == legacyRun && !s.ObservedOnly {
			sawLegacy = true
		}
		if s.ID == "proc-run-"+gapRun && s.Managed && s.ManagedRunID == gapRun && s.ObservedOnly {
			sawGap = true
		}
	}
	if !sawLegacy || !sawGap {
		t.Fatalf("missing expected managed rows: legacy=%v gap=%v sessions=%+v", sawLegacy, sawGap, cat.Sessions)
	}
	for _, p := range cat.Inventory.Panes {
		if p.SessionID == "proc-run-"+gapRun || p.Managed && p.SessionID == "" {
			t.Fatalf("unidentified gap leaked into Inventory viewer binding: %+v", p)
		}
	}

	// Discover + Project + Targets must work without falling back to invalid AX_CONFIG.
	cat.Discover(context.Background(), cfg, m)
	if cat.InventoryErr != nil {
		t.Fatalf("Discover failed: %v", cat.InventoryErr)
	}
	proj := cat.Project(cfg.HarnessNames(), nil, true)
	if len(proj.NonAgents) == 0 {
		t.Fatalf("expected non-agent pane from private tmux shell, got %+v", proj.NonAgents)
	}

	// A second IndexCatalog must take a fresh broker observation (no stale cache).
	cat2 := IndexCatalog(cfg, m)
	if cat2.InventoryErr != nil {
		t.Fatalf("second IndexCatalog failed: %v", cat2.InventoryErr)
	}
	if legacyCalls.Load() != 2 || gapCalls.Load() != 2 {
		t.Fatalf("second IndexCatalog did not refresh census: legacy=%d gap=%d, want 2 each", legacyCalls.Load(), gapCalls.Load())
	}

	// RefreshCatalogWithMux must also share one broker.Census wave.
	ref := RefreshCatalogWithMux(cfg, m, cat2.Sessions)
	if ref.InventoryErr != nil || ref.Inventory == nil {
		t.Fatalf("RefreshCatalogWithMux failed: inv=%+v err=%v", ref.Inventory, ref.InventoryErr)
	}
	if legacyCalls.Load() != 3 || gapCalls.Load() != 3 {
		t.Fatalf("RefreshCatalogWithMux used more than one census wave: legacy=%d gap=%d, want 3 each", legacyCalls.Load(), gapCalls.Load())
	}

	// Concurrent IndexCatalog calls must stay race-free and each observe fresh state.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			c := IndexCatalog(cfg, m)
			if c.InventoryErr != nil {
				t.Errorf("concurrent IndexCatalog: %v", c.InventoryErr)
			}
		})
	}
	wg.Wait()
	if legacyCalls.Load() != 7 || gapCalls.Load() != 7 {
		t.Fatalf("concurrent IndexCatalog wave count = (%d,%d), want (7,7)", legacyCalls.Load(), gapCalls.Load())
	}
}

func TestRequestScopedHarnessMatchingWithoutConfigReload(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "ax.toml")
	t.Setenv("AX_CONFIG", cfgPath)
	// Poison AX_CONFIG so any nil-harness fallback to config.Load() loses custom
	// harnesses and fails verification.
	if err := os.WriteFile(cfgPath, []byte("invalid=["), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Harnesses = append(cfg.Harnesses,
		config.Harness{Name: "mycodex", Format: "codex", Launch: "mycodex", Resume: "mycodex resume {id}"},
		config.Harness{Name: "mypi", Format: "pi", Launch: "mypi", Resume: "mypi --session-id {id}"},
	)
	names := cfg.HarnessNames()
	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	codexPane := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "work:1.0", Cmd: "mycodex", Agent: "mycodex", PID: 101, SessionID: "t1", SessionVerified: true}
	piPane := mux.Pane{ID: "%2", Location: loc, Window: "@1", Locator: "work:1.1", Cmd: "mypi", Agent: "mypi", PID: 102}
	shellPane := mux.Pane{ID: "%3", Location: loc, Window: "@1", Locator: "work:1.2", Cmd: "zsh", PID: 103}

	// IdentifyPanesForConfig (including NeedsOpenFDs) must recognize custom
	// harnesses without calling config.Load().
	panes := []mux.Pane{codexPane, piPane, shellPane}
	mux.IdentifyPanesForConfig(panes, cfg)
	if !mux.IsCodexPaneForConfig(codexPane, names, cfg.Harnesses) {
		t.Fatal("IsCodexPaneForConfig did not match custom codex harness")
	}
	if !mux.IsPiPaneForConfig(piPane, names, cfg.Harnesses) {
		t.Fatal("IsPiPaneForConfig did not match custom pi harness")
	}
	if !mux.IsCodexHarnessName("mycodex", cfg.Harnesses) {
		t.Fatal("IsCodexHarnessName did not match custom codex harness")
	}
	if err := adopt.VerifyPaneSession(nil, codexPane, "t1", names, cfg.Harnesses); err != nil {
		t.Fatalf("VerifyPaneSession failed with explicit harnesses: %v", err)
	}

	inv := mux.Inventory{
		Scope:   "tmux:synthetic",
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
		Panes:   []mux.Pane{codexPane, shellPane},
	}
	inv.IdentifyExternalPanes(cfg)
	if got := inv.Harnesses(); len(got) != len(cfg.Harnesses) {
		t.Fatalf("Inventory.Harnesses len = %d, want %d", len(got), len(cfg.Harnesses))
	}
	saved := []session.Session{{Details: session.Details{ID: "t1", Harness: "mycodex"}, Format: "codex"}}
	rows, _, outInv, err := adopt.DiscoverWithInventory(&fakeMux{active: true, inv: inv}, saved, names, &inv, nil)
	if err != nil {
		t.Fatalf("DiscoverWithInventory failed: %v", err)
	}
	nonAgents, _ := adopt.NonAgentPanes(outInv, rows, names)
	if len(nonAgents) != 1 || nonAgents[0].Process != "zsh" {
		t.Fatalf("NonAgentPanes under poisoned AX_CONFIG = %+v, want [zsh]", nonAgents)
	}
}
