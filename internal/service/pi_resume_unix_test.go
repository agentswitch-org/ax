//go:build darwin || linux

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

func TestPiResumeRequiresConfirmationAfterPlacement(t *testing.T) {
	for _, backend := range []string{"tmux", "tern", "rex"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("XDG_STATE_HOME", root)
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			if err := os.WriteFile(filepath.Join(root, "pi"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
				t.Fatal(err)
			}
			const id = "10000000-0000-4000-8000-000000000051"
			file := filepath.Join(root, "saved.jsonl")
			if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"type":"session","id":%q}`, id)), 0600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Default()
			cfg.Mux, cfg.Muxes = backend, nil
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := &ompOpeningMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: backend + ":test", Complete: true}}, cancel: cancel}
			svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: id, Harness: "pi", Dir: root}, Format: "pi", File: file}}
			}})
			if err := svc.Resume(ctx, ResumeOptions{ID: id, NoFocus: true}); !errors.Is(err, context.Canceled) || len(m.opened) != 1 {
				t.Fatalf("%s: expected one placement and route confirmation wait, got opened=%v err=%v", backend, m.opened, err)
			}
		})
	}
}

func TestPiForkRequiresConfirmationAfterPlacement(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "pi"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const id = "10000000-0000-4000-8000-000000000052"
	file := filepath.Join(root, "source.jsonl")
	if err := os.WriteFile(file, []byte(`{"type":"session","version":3,"id":"`+id+`"}
{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"original"}}
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tmux", nil
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "pi" {
			cfg.Harnesses[i].Stores = []config.Store{{Glob: filepath.Join(root, "store", "sessions", "*", "*.jsonl")}}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &ompOpeningMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Complete: true}}, cancel: cancel}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "pi", Dir: root}, Format: "pi", File: file}}
	}})
	res, err := svc.Fork(ctx, ForkOptions{ID: id, Harness: "pi", Name: "copy"})
	if err != nil || res.ID == "" || res.ID == id || res.Launched || res.LaunchError != context.Canceled.Error() || len(m.opened) != 1 {
		t.Fatalf("expected one saved Pi fork and unconfirmed launch: %+v, %v, %v", res, err, m.opened)
	}
}

type piManagedFixtureMux struct {
	*fakeMux
	t *testing.T
}

func (m *piManagedFixtureMux) Open(dir, title, command, id, target string, focus bool) error {
	if err := m.fakeMux.Open(dir, title, command, id, target, focus); err != nil {
		return err
	}
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = dir
	f, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	go io.Copy(io.Discard, f)
	m.t.Cleanup(func() {
		f.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	m.mu.Lock()
	idx := len(m.inv.Panes) + 1
	m.inv.Panes = append(m.inv.Panes, mux.Pane{
		ID:       fmt.Sprintf("%%%d", idx),
		Locator:  fmt.Sprintf("work:%d.0", idx),
		Tag:      id,
		Cmd:      "ax",
		PID:      cmd.Process.Pid,
		Location: mux.Location{Instance: "tmux:fixture", SessionID: "$1", WindowID: fmt.Sprintf("@%d", idx)},
	})
	m.mu.Unlock()
	return nil
}

// Inventory mirrors managedInventory/bindViewers: an unattached __ax_run pane
// exposes no verified Session until the broker reports its viewer client PID.
func (m *piManagedFixtureMux) Inventory() (mux.Inventory, error) {
	inv, err := m.fakeMux.Inventory()
	if err != nil {
		return inv, err
	}
	runs := broker.List()
	for i := range inv.Panes {
		p := &inv.Panes[i]
		p.Managed, p.SessionVerified, p.SessionID, p.Agent = false, false, "", ""
		for _, run := range runs {
			if slices.Contains(run.Clients, p.PID) {
				p.Managed, p.SessionVerified, p.SessionID, p.Agent = true, true, run.ID, run.Harness
				if inv.LiveSessions == nil {
					inv.LiveSessions = map[string]mux.Pane{}
				}
				inv.LiveSessions[run.ID] = *p
				break
			}
		}
	}
	return inv, nil
}

func writeFakePiHarness(t *testing.T, root string) config.Config {
	t.Helper()
	script := `#!/bin/sh
if [ "$1" = "--no-extensions" ]; then
  echo "  --tui-mode <mode>"
  exit 0
fi
dir="$XDG_STATE_HOME/ax/pi-tui"
mkdir -p "$dir"
printf '%s\t%s' "$AX_SESSION_ID" "$AX_SESSION_ID" > "$dir/$$.tmp"
mv "$dir/$$.tmp" "$dir/$$"
stty raw -echo 2>/dev/null || true
exec /bin/cat >> "$HOME/input"
`
	if err := os.WriteFile(filepath.Join(root, "pi"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tmux", nil
	return cfg
}

func TestPiResumeVerifiesExactOwnerAndGeneration(t *testing.T) {
	_, root := managedFixture(t)
	_ = writeFakePiHarness(t, root)
	id := uuid.NewString()
	key := uuid.NewString()
	cancel, err := broker.ExpectLaunch(id, key)
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	info, err := broker.Start(t.Context(), broker.Spec{
		ID: id, LaunchKey: key, Harness: "pi", Format: "pi", Dir: root, Env: os.Environ(),
		Argv: []string{"/bin/sh", "-c", `exec /bin/cat`},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), id, info.RunID)
	if err := live.StartPi(id, info.PID); err != nil {
		t.Fatal(err)
	}
	routePath := axdir.StatePath("pi-tui", strconv.Itoa(info.PID))
	if err := axdir.WriteFileAtomic(routePath, []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	// Connect a real viewer so info.Clients contains a verified viewer PID.
	viewer := exec.CommandContext(t.Context(), os.Args[0], "__ax_view", id, info.RunID)
	tty, err := pty.Start(viewer)
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, tty)
	defer func() {
		tty.Close()
		_ = viewer.Process.Kill()
		_ = viewer.Wait()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cur, ok := broker.Lookup(id); ok && slices.Contains(cur.Clients, viewer.Process.Pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("viewer did not attach")
		}
		time.Sleep(20 * time.Millisecond)
	}
	m := &piManagedFixtureMux{
		fakeMux: &fakeMux{active: true, inv: mux.Inventory{
			Scope:    "tmux:fixture",
			Complete: true,
			Panes: []mux.Pane{{
				ID:       "%1",
				Locator:  "work:1.0",
				Tag:      id,
				Cmd:      "ax",
				PID:      viewer.Process.Pid,
				Location: mux.Location{Instance: "tmux:fixture", SessionID: "$1", WindowID: "@1"},
			}},
		}},
		t: t,
	}
	if _, _, err := waitForRoutedLaunchOwner(t.Context(), m, id, "", uuid.NewString(), true); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("wrong launch key accepted: %v", err)
	}
	pane, confirmed, err := waitForRoutedLaunchOwner(t.Context(), m, id, "", key, true)
	if err != nil || pane.ID != "%1" || confirmed.RunID != info.RunID || confirmed.LaunchKey != key || !confirmed.InitialLaunch {
		t.Fatalf("exact owner confirmation failed: pane=%+v info=%+v err=%v", pane, confirmed, err)
	}
	// Replay with the same LaunchKey after the initial run stopped must fail requireInitial.
	if err := broker.Stop(t.Context(), id, info.RunID); err != nil {
		t.Fatal(err)
	}
	replay, err := broker.Start(t.Context(), broker.Spec{
		ID: id, LaunchKey: key, Harness: "pi", Format: "pi", Dir: root, Env: os.Environ(),
		Argv: []string{"/bin/sh", "-c", `exec /bin/cat`},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), id, replay.RunID)
	if _, _, err := waitForRoutedLaunchOwner(t.Context(), m, id, "", key, true); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("replayed launch accepted: %v", err)
	}
}

func TestPiConcurrentDetachedResumeAndColdSend(t *testing.T) {
	_, root := managedFixture(t)
	cfg := writeFakePiHarness(t, root)
	dormant := uuid.NewString()
	cold := uuid.NewString()
	writeTranscript := func(id string) string {
		path := filepath.Join(root, "sessions", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q}`+"\n", id, root)), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	rows := []session.Session{
		{Details: session.Details{ID: dormant, Harness: "pi", Dir: root}, Format: "pi", File: writeTranscript(dormant)},
		{Details: session.Details{ID: cold, Harness: "pi", Dir: root}, Format: "pi", File: writeTranscript(cold)},
	}
	defer func() {
		for _, id := range []string{dormant, cold} {
			if info, ok := broker.Lookup(id); ok {
				_ = broker.Stop(context.Background(), id, info.RunID)
			}
		}
	}()
	m := &piManagedFixtureMux{fakeMux: &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Complete: true}}, t: t}
	newSvc := func() *Service {
		return New(Options{
			Mux:           m,
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return slices.Clone(rows) },
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Two separate Service instances simulate concurrent CLI `ax attach --detach`
	// processes with no shared in-memory recentOpens state.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		svc := newSvc()
		wg.Go(func() {
			errs[i] = svc.Resume(ctx, ResumeOptions{ID: dormant, Args: "--no-mcp --no-tools --tui-mode regular", NoFocus: true})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent detached Pi resume %d failed: %v", i, err)
		}
	}
	owner, ok := broker.Lookup(dormant)
	if !ok || !owner.InitialLaunch || owner.RunID == "" || !managedRouteReady(owner) {
		t.Fatalf("resumed Pi owner not confirmed: %+v (ok=%t)", owner, ok)
	}
	if len(m.opened) != 1 {
		t.Fatalf("concurrent detached Pi resume opened %d panes, want 1: %v", len(m.opened), m.opened)
	}
	// Genuine repeat detached resume must reuse the exact same generation with no extra pane.
	if err := newSvc().Resume(ctx, ResumeOptions{ID: dormant, Args: "--no-mcp --no-tools --tui-mode regular", NoFocus: true}); err != nil {
		t.Fatalf("repeat detached Pi resume failed: %v", err)
	}
	if after, ok := broker.Lookup(dormant); !ok || after.RunID != owner.RunID || after.LaunchKey != owner.LaunchKey || len(m.opened) != 1 {
		t.Fatalf("repeat resume changed owner or opened duplicate pane: before=%+v after=%+v opened=%d", owner, after, len(m.opened))
	}

	// Cold send to a stopped Pi session must open one pane, confirm its route, and deliver text.
	if err := newSvc().Send(ctx, SendOptions{ID: cold, Text: "fixture message", Enter: true, ResumeIfStopped: true}); err != nil {
		t.Fatalf("cold Pi send failed: %v", err)
	}
	if len(m.opened) != 2 {
		t.Fatalf("cold Pi send opened unexpected pane count: %d (%v)", len(m.opened), m.opened)
	}
	awaitManagedFile(t, filepath.Join(root, "input"), "fixture message\r")
}
