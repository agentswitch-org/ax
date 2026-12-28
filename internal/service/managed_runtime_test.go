//go:build darwin || linux

package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/google/uuid"
)

func TestManagedRuntimeTracksNativeStopAndLostJournal(t *testing.T) {
	cfg, root := managedFixture(t)
	id := uuid.NewString()
	info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: "fixture", Dir: root, Env: os.Environ(), Argv: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
	row := session.Session{Details: session.Details{ID: id, Harness: "fixture"}, Managed: true, ManagedRun: &info, ManagedRunID: info.RunID}
	svc := New(Options{LocalOnly: true, Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
	if _, _, err := svc.ManagedRuntime(t.Context(), id, "other"); !errors.Is(err, ErrManagedChanged) {
		t.Fatal("accepted stale run", err)
	}
	if rt, file, err := svc.ManagedRuntime(t.Context(), id, info.RunID); err != nil || file != nil || rt.Activity != state.Idle {
		t.Fatal("pre-save runtime", rt, file, err)
	}
	row.File = filepath.Join(root, "journal")
	if err := os.WriteFile(row.File, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	row.TurnState, row.TurnAt = "working", time.Now()
	if rt, file, err := svc.ManagedRuntime(t.Context(), id, info.RunID); err != nil || file == nil || rt.Activity != state.Working || !rt.SignalAt.Equal(row.TurnAt) {
		t.Fatal("missed native start", rt, file, err)
	}
	row.TurnState, row.TurnAt = "stop", time.Now()
	if rt, _, err := svc.ManagedRuntime(t.Context(), id, info.RunID); err != nil || rt.Activity != state.Idle || !rt.StoppedAt.Equal(row.TurnAt) {
		t.Fatal("missed immediate native stop", rt, err)
	}
	if err := os.Remove(row.File); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.ManagedRuntime(t.Context(), id, info.RunID); !errors.Is(err, ErrNotFound) {
		t.Fatal("lost journal treated as empty", err)
	}
}
