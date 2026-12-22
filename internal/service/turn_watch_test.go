package service

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestJournalHintWithoutInventoryChange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "fixture.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	appendLine := func(line string) {
		if _, err := f.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	appendLine(`{"type":"session","id":"saved","version":3}`)
	appendLine(`{"type":"message","message":{"role":"user","content":"question"}}`)
	synctest.Test(t, func(t *testing.T) {
		var indexes atomic.Int32
		svc := New(Options{
			Mux: mux.New("none"), PollInterval: time.Hour,
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none", NodeID: "fixture"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				indexes.Add(1)
				return []session.Session{{Details: session.Details{ID: "saved", Harness: "omp"}, Format: "omp", File: path}}
			},
		})
		events, stop := svc.Subscribe(t.Context())
		defer stop()
		if ev := <-events; ev.Type != EventSnapshot {
			t.Fatalf("first event: %+v", ev)
		}
		read := func() []session.Turn {
			turns, _, err := svc.ReadTurnsWithOptions(t.Context(), "saved", TurnOptions{Watch: true, IncludeTools: true})
			if err != nil {
				t.Fatal(err)
			}
			return turns
		}
		if got := read(); len(got) != 1 || got[0].Text != "question" {
			t.Fatalf("before append: %+v", got)
		}
		appendLine(`{"type":"message","message":{"role":"assistant","content":"answer"}}`)
		// A second browser sees the write first. It must not swallow the first one's notification.
		if got := read(); len(got) != 2 || got[1].Text != "answer" {
			t.Fatalf("after append: %+v", got)
		}
		before := indexes.Load()
		select {
		case ev := <-events:
			if ev.Type != EventTurnsChanged || ev.SessionID != "saved" || ev.Snapshot != nil {
				t.Fatalf("unexpected event: %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("no journal hint within one second")
		}
		appendLine(`{"type":"message","message":{"role":"user","content":"another"}}`)
		time.Sleep(time.Second)
		synctest.Wait()
		if len(events) != 0 || indexes.Load() != before {
			t.Fatal("a consumed watch kept sending events or triggered a full inventory")
		}
		read()
		time.Sleep(time.Minute)
		appendLine(`{"type":"message","message":{"role":"assistant","content":"late"}}`)
		time.Sleep(time.Second)
		synctest.Wait()
		if len(events) != 0 {
			t.Fatal("expired watch sent an event")
		}
	})
}
