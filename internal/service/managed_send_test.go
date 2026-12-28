//go:build darwin || linux

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestManagedSendPinsBeforeWaitingWithoutInventory(t *testing.T) {
	cfg, root := managedFixture(t)
	id := uuid.NewString()
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }})
	// Instrument the default inventory, not a caller-supplied snapshot.
	svc.indexFn = func(config.Config) []session.Session {
		t.Error("exact local managed send scanned the index")
		return nil
	}
	start := func(dir string) broker.Info {
		t.Helper()
		info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: "fixture", Dir: dir, Env: os.Environ(),
			Argv: []string{"/bin/sh", "-c", `stty raw -echo && echo ready > ready && exec /bin/cat >> input`}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
		awaitManagedFile(t, filepath.Join(dir, "ready"), "ready\n")
		return info
	}
	old := start(root)
	// A valid broker pin must not override an injected selection's veto.
	row := session.Session{Details: session.Details{ID: id, Harness: old.Harness}, Managed: true, ManagedRunID: "old"}
	indexed := New(Options{Mux: mux.New("none"), LoadConfig: svc.loadCfg, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{row}
	}})
	checkVeto := func(want error) {
		t.Helper()
		submit := indexed.Send(t.Context(), SendOptions{ID: id, RunID: old.RunID, Text: "wrong", Enter: true})
		_, prompt := indexed.SendACPReady(t.Context(), id, old.RunID, "wrong", 0)
		_, interrupt := indexed.InterruptACPReady(t.Context(), id, old.RunID, 0)
		if !errors.Is(submit, want) || !errors.Is(prompt, want) || !errors.Is(interrupt, want) {
			t.Fatalf("expected %v; submit=%v ACP prompt=%v interrupt=%v", want, submit, prompt, interrupt)
		}
	}
	checkVeto(ErrRunChanged)
	row.ManagedRunID, row.ObservedOnly = old.RunID, true
	checkVeto(ErrObservedOnly)
	row.ObservedOnly = false
	indexed.recordLocalLaunchAlias(id, uuid.NewString())
	checkVeto(ErrRunChanged)
	if err := svc.Send(t.Context(), SendOptions{ID: "unknown/" + id, Text: "wrong host"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("host-qualified input redirected locally: %v", err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: id}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty input: %v", err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: id, Text: "first"}); err != nil {
		t.Fatal(err)
	}
	awaitManagedFile(t, filepath.Join(root, "input"), "first")
	pinned := SendOptions{ID: id, RunID: old.RunID, Text: "pinned", Enter: true, RequestID: uuid.NewString()}
	if err := svc.Send(t.Context(), pinned); err != nil {
		t.Fatal(err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: id, RunID: old.RunID, Interrupt: true}); err != nil {
		t.Fatal(err)
	}
	awaitManagedFile(t, filepath.Join(root, "input"), "firstpinned\r\x03")

	// Replace the owner while a send is queued behind a different mutation.
	// It must fail, not retry the command or resume on the replacement.
	unlock := svc.lockSession(id)
	done := make(chan error, 1)
	go func() {
		done <- svc.Send(t.Context(), SendOptions{ID: id, Text: "wrong run", Enter: true, ResumeIfStopped: true})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		svc.sessLockMu.Lock()
		queued := svc.sessLocks[id].refs == 2
		svc.sessLockMu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("send did not wait for the Session lock")
		}
		time.Sleep(time.Millisecond)
	}
	if err := broker.Stop(t.Context(), id, old.RunID); err != nil {
		unlock()
		t.Fatal(err)
	}
	next := start(t.TempDir())
	unlock()
	if err := <-done; err == nil {
		t.Fatal("send redirected to a replacement owner")
	}
	if replayed, err := svc.SendWithReceipt(t.Context(), pinned); !replayed || err != nil {
		t.Fatalf("lost receipt for prior run: %t %v", replayed, err)
	}
	pinned.RequestID = uuid.NewString()
	if err := svc.Send(t.Context(), pinned); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("accepted stale pin: %v", err)
	}
	pinned.RunID = next.RunID
	if err := svc.Send(t.Context(), pinned); err != nil {
		t.Fatalf("rejection poisoned request ID: %v", err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: id, Text: "second", Enter: true}); err != nil {
		t.Fatal(err)
	}
	awaitManagedFile(t, filepath.Join(next.Dir, "input"), "pinned\rsecond\r")
}

func TestPinnedInputRequiresNativeRoute(t *testing.T) {
	for format, start := range map[string]func(string, int) error{"pi": live.StartPi, "omp": live.StartOMP} {
		t.Run(format, func(t *testing.T) {
			cfg, root := managedFixture(t)
			svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }})
			id := uuid.NewString()
			info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: format, Dir: root, Env: os.Environ(),
				Argv: []string{"/bin/sh", "-c", `stty raw -echo && echo ready > ready && exec /bin/cat > input`}})
			if err != nil {
				t.Fatal(err)
			}
			path := axdir.StatePath(format+"-tui", strconv.Itoa(info.PID))
			report := func(active string) {
				t.Helper()
				if err := axdir.WriteFileAtomic(path, []byte(id+"\t"+active), 0600); err != nil {
					t.Fatal(err)
				}
			}
			defer func() {
				report(id)
				_ = broker.Stop(context.Background(), id, info.RunID)
			}()
			awaitManagedFile(t, filepath.Join(root, "ready"), "ready\n")
			if err := start(id, info.PID); err != nil {
				t.Fatal(err)
			}
			if current, ok := broker.Lookup(id); !ok || current.RunID != info.RunID {
				t.Fatal("fixture lacks a provisional broker owner")
			}
			inputs := []SendOptions{
				{ID: id, RunID: info.RunID, Text: "draft", RequestID: uuid.NewString()},
				{ID: id, RunID: info.RunID, Text: "submit", Enter: true},
				{ID: id, RunID: info.RunID, Interrupt: true},
			}
			reject := func() {
				t.Helper()
				for _, opts := range inputs {
					if err := svc.Send(t.Context(), opts); !errors.Is(err, ErrRunChanged) {
						t.Fatalf("unverified native input %+v: %v", opts, err)
					}
				}
			}
			reject()
			indexed := New(Options{Mux: mux.New("none"), LoadConfig: svc.loadCfg, IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: id, Harness: format}, Managed: true, ManagedRunID: info.RunID}}
			}})
			if routed, ok := broker.LookupRouted(id); !ok || routed.RunID != info.RunID {
				t.Fatal("fixture lacks a provisional fast route")
			}
			unpinned := []SendOptions{
				{ID: id, Text: "draft"},
				{ID: id, Text: "submit", Enter: true, ResumeIfStopped: true},
				{ID: id, Interrupt: true},
			}
			for _, client := range []*Service{svc, indexed} {
				for _, opts := range unpinned {
					if err := client.Send(t.Context(), opts); !errors.Is(err, ErrRunChanged) {
						t.Fatalf("provisional managed input %+v: %v", opts, err)
					}
				}
			}
			report(id)
			for _, client := range []*Service{svc, indexed} {
				for _, opts := range unpinned {
					if err := client.Send(t.Context(), opts); err != nil {
						t.Fatalf("confirmed managed input %+v: %v", opts, err)
					}
				}
			}
			for _, opts := range inputs {
				if err := svc.Send(t.Context(), opts); err != nil {
					t.Fatal(err)
				}
			}
			inputs[0].RequestID = uuid.NewString()
			stale := time.Now().Add(-time.Minute)
			if err := os.Chtimes(path, stale, stale); err != nil {
				t.Fatal(err)
			}
			reject()
			next := uuid.NewString()
			report(next)
			reject()
			if err := svc.Send(t.Context(), SendOptions{ID: next, RunID: info.RunID, Text: "next", Enter: true}); err != nil {
				t.Fatal(err)
			}
			awaitManagedFile(t, filepath.Join(root, "input"), "draftsubmit\r\x03draftsubmit\r\x03draftsubmit\r\x03next\r")
		})
	}
}
