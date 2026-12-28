//go:build darwin || linux

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/google/uuid"
)

func waitACPReady(t *testing.T, svc *Service, id, run string, check func(ACPReadiness) bool) ACPReadiness {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		got, err := svc.ACPReadiness(t.Context(), id, run)
		if err == nil && check(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("ACPReadiness did not reach expected state: last=%+v err=%v", got, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestACPReadinessPreservesInitializedPiAndRejectsProvisional(t *testing.T) {
	cfg, root := managedFixture(t)
	project := filepath.Join(root, "project")
	if err := os.MkdirAll(project, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "project-link")
	if err := os.Symlink(project, link); err != nil {
		t.Fatal(err)
	}
	inputLog := filepath.Join(root, "pi.input")
	id := uuid.NewString()
	info, err := broker.Start(t.Context(), broker.Spec{
		ID:      id,
		Harness: "pi",
		Format:  "pi",
		Dir:     link,
		Env:     os.Environ(),
		Argv:    []string{"/bin/sh", "-c", `stty raw -echo && printf '\033[?2004hPI_READY' && exec /bin/cat >> "$1"`, "pi", inputLog},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })

	row := session.Session{
		Details:      session.Details{ID: id, Harness: "pi", Dir: project},
		Managed:      true,
		Format:       "pi",
		ManagedRunID: info.RunID,
		ManagedRun:   &info,
	}
	svc := New(Options{
		LocalOnly:     true,
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} },
	})

	// Provisional Pi without native route must be rejected.
	if _, err := svc.ACPReadiness(t.Context(), id, info.RunID); !errors.Is(err, ErrManagedChanged) {
		t.Fatalf("provisional Pi ACPReadiness = %v, want ErrManagedChanged", err)
	}
	if _, err := svc.SendACPReady(t.Context(), id, info.RunID, "early", 0); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("provisional Pi SendACPReady = %v, want ErrRunChanged", err)
	}

	// Register real Pi route + fresh marker (unsaved fresh managed Pi).
	if err := live.StartPi(id, info.PID); err != nil {
		t.Fatal(err)
	}
	route := axdir.StatePath("pi-tui", strconv.Itoa(info.PID))
	if err := os.WriteFile(route, []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(route+".fresh", []byte(id+"\t"+info.RunID+"\t"+filepath.Join(root, "pi-future.jsonl")), 0600); err != nil {
		t.Fatal(err)
	}

	wantDir, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	got := waitACPReady(t, svc, id, info.RunID, func(r ACPReadiness) bool { return r.PTYReady })
	if got.RunID != info.RunID || got.Dir != wantDir || !got.HistoryReady || got.UnsubmittedDraft || got.Runtime.Activity != state.Idle {
		t.Fatalf("initialized Pi ACPReadiness = %+v, want dir=%q ready history", got, wantDir)
	}

	seq, err := svc.SendACPReady(t.Context(), id, info.RunID, "hello pi", got.InputSeq)
	if err != nil {
		t.Fatalf("SendACPReady: %v", err)
	}
	if seq <= got.InputSeq {
		t.Fatalf("InputSeq did not advance: %d <= %d", seq, got.InputSeq)
	}
	awaitManagedFile(t, inputLog, "\x1b[200~hello pi\x1b[201~\r")
}

func TestACPReadinessGuardsCookedPTYDraftDirMismatchAndStaleRun(t *testing.T) {
	cfg, root := managedFixture(t)
	projectA := filepath.Join(root, "proj-a")
	projectB := filepath.Join(root, "proj-b")
	for _, dir := range []string{projectA, projectB} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("cooked idle PTY is not ready", func(t *testing.T) {
		cfg := cfg
		cfg.Harnesses = []config.Harness{{Name: "codex", Format: "codex", AlwaysYOLO: true}}
		inputLog := filepath.Join(root, "cooked.input")
		id := uuid.NewString()
		info, err := broker.Start(t.Context(), broker.Spec{
			ID:      id,
			Harness: "codex",
			Format:  "codex",
			Dir:     projectA,
			Env:     os.Environ(),
			Argv:    []string{"/bin/sh", "-c", `printf 'booting\r\n' && exec /bin/cat >> "$1"`, "codex", inputLog},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
		journal := filepath.Join(root, "codex.jsonl")
		if err := os.WriteFile(journal, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		row := session.Session{
			Details:      session.Details{ID: id, Harness: "codex", Dir: projectA},
			Managed:      true,
			Format:       "codex",
			File:         journal,
			ManagedRunID: info.RunID,
			ManagedRun:   &info,
		}
		svc := New(Options{
			LocalOnly:     true,
			Mux:           mux.New("none"),
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{row} },
		})

		got := waitACPReady(t, svc, id, info.RunID, func(r ACPReadiness) bool { return r.HasOutput })
		if got.Runtime.Activity != state.Idle || !got.Runtime.Yolo {
			t.Fatalf("expected idle runtime with configured permissions, got %+v", got.Runtime)
		}
		if got.PTYReady || got.RawMode || got.BracketedPaste {
			t.Fatalf("idle cooked PTY must not report PTYReady: %+v", got)
		}
		if _, err := svc.SendACPReady(t.Context(), id, info.RunID, "hello", got.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("SendACPReady on cooked PTY = %v, want ErrNotReady", err)
		}
		if data, err := os.ReadFile(inputLog); err == nil && len(data) != 0 {
			t.Fatalf("cooked PTY received bytes despite ErrNotReady: %q", data)
		}
	})

	t.Run("dir mismatch draft stale run and lost journal", func(t *testing.T) {
		inputLog := filepath.Join(root, "ready.input")
		id := uuid.NewString()
		info, err := broker.Start(t.Context(), broker.Spec{
			ID:      id,
			Harness: "codex",
			Format:  "codex",
			Dir:     projectA,
			Env:     os.Environ(),
			Argv:    []string{"/bin/sh", "-c", `stty raw -echo && printf '\033[?2004hREADY' && exec /bin/cat >> "$1"`, "codex", inputLog},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
		journal := filepath.Join(root, "codex2.jsonl")
		if err := os.WriteFile(journal, []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		row := session.Session{
			Details:      session.Details{ID: id, Harness: "codex", Dir: projectB},
			Managed:      true,
			Format:       "codex",
			File:         journal,
			ManagedRunID: info.RunID,
			ManagedRun:   &info,
		}
		svc := New(Options{
			LocalOnly:     true,
			Mux:           mux.New("none"),
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{row} },
		})

		// Mismatched row.Dir vs info.Dir leaves canonical Dir empty (unverified).
		got := waitACPReady(t, svc, id, info.RunID, func(r ACPReadiness) bool { return r.PTYReady })
		if got.Dir != "" {
			t.Fatalf("mismatched info.Dir/row.Dir returned Dir=%q, want empty", got.Dir)
		}

		// Stale run pin is rejected.
		if _, err := svc.ACPReadiness(t.Context(), id, strings.Repeat("f", 32)); !errors.Is(err, ErrManagedChanged) {
			t.Fatalf("stale run ACPReadiness = %v, want ErrManagedChanged", err)
		}
		if _, err := svc.SendACPReady(t.Context(), id, strings.Repeat("f", 32), "hi", got.InputSeq); !errors.Is(err, ErrRunChanged) {
			t.Fatalf("stale run SendACPReady = %v, want ErrRunChanged", err)
		}
		if _, err := svc.InterruptACPReady(t.Context(), id, strings.Repeat("f", 32), got.InputSeq); !errors.Is(err, ErrRunChanged) {
			t.Fatalf("stale run InterruptACPReady = %v, want ErrRunChanged", err)
		}

		// Staged draft blocks SendACPReady with ErrNotReady.
		if err := broker.Send(t.Context(), id, info.RunID, "existing draft", false, false); err != nil {
			t.Fatal(err)
		}
		got, err = svc.ACPReadiness(t.Context(), id, info.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if !got.UnsubmittedDraft {
			t.Fatalf("expected UnsubmittedDraft=true after staged draft, got %+v", got)
		}
		if _, err := svc.SendACPReady(t.Context(), id, info.RunID, "blocked", got.InputSeq); !errors.Is(err, ErrNotReady) {
			t.Fatalf("SendACPReady with draft = %v, want ErrNotReady", err)
		}

		// Lost journal fails closed with ErrNotFound.
		if err := os.Remove(journal); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ACPReadiness(t.Context(), id, info.RunID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("lost journal ACPReadiness = %v, want ErrNotFound", err)
		}
	})
}
