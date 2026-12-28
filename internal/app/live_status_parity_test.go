package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/follow"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

type parityMux struct {
	inactiveMux
	inv         mux.Inventory
	screens     map[string]string
	invCalls    int
	screenCalls int
}

func (m *parityMux) Active() bool { return true }

func (m *parityMux) Inventory() (mux.Inventory, error) {
	m.invCalls++
	return m.inv, nil
}

func (m *parityMux) ReadScreen(target string) (string, error) {
	m.screenCalls++
	return m.screens[target], nil
}

func TestReadLiveStatusParityWithService(t *testing.T) {
	isolate(t)
	dir := t.TempDir()
	now := time.Now().UTC()

	writeActiveClaude := func(name string) string {
		p := filepath.Join(dir, name+".jsonl")
		data := `{"type":"user","timestamp":"2026-12-16T04:00:00Z","message":{"role":"user","content":"run checks"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-12-16T04:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test","description":"Run tests"}}]}}` + "\n"
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	cfg := config.Default()

	t.Run("managed fast path skips mux and matches service", func(t *testing.T) {
		path := writeActiveClaude("managed-working")
		run := &broker.Info{ID: "managed-1", Harness: "claude", Format: "claude", RunID: "run-m1", PID: os.Getpid(), Started: now.Add(-time.Minute)}
		sess := session.Session{
			Details:    session.Details{ID: run.ID, Harness: "claude", Last: now},
			Format:     "claude",
			File:       path,
			Managed:    true,
			ManagedRun: run,
			TurnState:  "working",
			TurnAt:     now,
		}
		m := &parityMux{}
		appLS := (App{mux: m}).computeReadLiveStatus(cfg, []session.Session{sess}, follow.Target{ID: sess.ID, Format: "claude", File: path})
		if m.invCalls != 0 || m.screenCalls != 0 {
			t.Fatalf("managed fast-path probed mux: inv=%d screen=%d", m.invCalls, m.screenCalls)
		}
		svc := service.New(service.Options{
			LocalOnly:     true,
			Mux:           m,
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{sess} },
		})
		_, svcLS, err := svc.TurnsWithStatus(context.Background(), sess.ID, 10, false)
		if err != nil {
			t.Fatal(err)
		}
		if m.invCalls != 0 || m.screenCalls != 0 {
			t.Fatalf("service managed fast-path probed mux: inv=%d screen=%d", m.invCalls, m.screenCalls)
		}
		if appLS == nil || !reflect.DeepEqual(*appLS, svcLS) || svcLS.Phase != "working" || svcLS.Tool != "Bash" {
			t.Fatalf("managed parity mismatch: app=%+v svc=%+v", appLS, svcLS)
		}

		// Waiting state parity on managed run.
		sess.TurnState = "blocked"
		appWait := (App{mux: m}).computeReadLiveStatus(cfg, []session.Session{sess}, follow.Target{ID: sess.ID, Format: "claude", File: path})
		svcWait := service.LocalLiveStatus(context.Background(), cfg, m, sess, []session.Session{sess})
		if appWait == nil || !reflect.DeepEqual(*appWait, svcWait) || svcWait.Phase != "waiting_input" {
			t.Fatalf("managed waiting parity mismatch: app=%+v svc=%+v", appWait, svcWait)
		}
	})

	t.Run("non-live gate suppresses stale transcript status and screen reads", func(t *testing.T) {
		path := writeActiveClaude("dormant")
		sess := session.Session{
			Details: session.Details{ID: "dormant-1", Harness: "claude", Last: now.Add(-time.Hour)},
			Format:  "claude",
			File:    path,
		}
		m := &parityMux{inv: mux.Inventory{LiveSessions: map[string]mux.Pane{}}}
		appLS := (App{mux: m}).computeReadLiveStatus(cfg, []session.Session{sess}, follow.Target{ID: sess.ID, Format: "claude", File: path})
		svc := service.New(service.Options{
			LocalOnly:     true,
			Mux:           m,
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{sess} },
		})
		_, svcLS, err := svc.TurnsWithStatus(context.Background(), sess.ID, 10, false)
		if err != nil {
			t.Fatal(err)
		}
		if appLS != nil || !svcLS.Empty() || m.screenCalls != 0 {
			t.Fatalf("non-live gate leaked status or read screen: app=%+v svc=%+v screens=%d", appLS, svcLS, m.screenCalls)
		}
	})

	t.Run("live pane screen fallback matches between CLI and service", func(t *testing.T) {
		path := filepath.Join(dir, "live-screen.jsonl")
		if err := os.WriteFile(path, []byte(`{"type":"user","timestamp":"2026-12-16T04:00:00Z","message":{"role":"user","content":"check"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-16T04:00:01Z","message":{"role":"assistant","content":"done"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loc := mux.Location{Instance: "tmux:default", SessionID: "$1", WindowID: "@1"}
		pane := mux.Pane{ID: "%7", Locator: "main:1.0", SessionID: "live-screen-1", Cmd: "claude", Agent: "claude", Location: loc}
		m := &parityMux{
			inv: mux.Inventory{
				Scope:        "tmux:default",
				Complete:     true,
				Panes:        []mux.Pane{pane},
				Windows:      map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				LiveSessions: map[string]mux.Pane{pane.SessionID: pane},
			},
			screens: map[string]string{
				pane.Target(): "⠋ Running unit checks (esc to interrupt)\n› ",
			},
		}
		sess := session.Session{
			Details: session.Details{ID: pane.SessionID, Harness: "claude", Last: now.Add(-time.Hour)},
			Format:  "claude",
			File:    path,
		}
		appLS := (App{mux: m}).computeReadLiveStatus(cfg, []session.Session{sess}, follow.Target{ID: sess.ID, Format: "claude", File: path})
		svc := service.New(service.Options{
			LocalOnly:     true,
			Mux:           m,
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{sess} },
		})
		_, svcLS, err := svc.TurnsWithStatus(context.Background(), sess.ID, 10, false)
		if err != nil {
			t.Fatal(err)
		}
		if appLS == nil || !reflect.DeepEqual(*appLS, svcLS) || svcLS.Phase != "working" || svcLS.Source != "screen" {
			t.Fatalf("screen fallback parity mismatch: app=%+v svc=%+v", appLS, svcLS)
		}
	})

	t.Run("stale managed viewer pane is non-live and never scraped", func(t *testing.T) {
		path := filepath.Join(dir, "managed-pane.jsonl")
		if err := os.WriteFile(path, []byte(`{"type":"user","timestamp":"2026-12-16T04:00:00Z","message":{"role":"user","content":"hi"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-16T04:00:01Z","message":{"role":"assistant","content":"ok"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		loc := mux.Location{Instance: "tmux:default", SessionID: "$1", WindowID: "@2"}
		pane := mux.Pane{ID: "%8", Locator: "main:2.0", SessionID: "managed-pane-1", Cmd: "claude", Agent: "claude", Managed: true, Location: loc}
		m := &parityMux{
			inv: mux.Inventory{
				Scope:        "tmux:default",
				Complete:     true,
				Panes:        []mux.Pane{pane},
				Windows:      map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				LiveSessions: map[string]mux.Pane{pane.SessionID: pane},
			},
			screens: map[string]string{pane.Target(): "⠋ Should not be scraped (esc to interrupt)\n"},
		}
		sess := session.Session{
			Details: session.Details{ID: pane.SessionID, Harness: "claude", Last: now.Add(-time.Hour)},
			Format:  "claude",
			File:    path,
		}
		if err := state.WriteHook(sess.ID, "input"); err != nil {
			t.Fatal(err)
		}
		appLS := (App{mux: m}).computeReadLiveStatus(cfg, []session.Session{sess}, follow.Target{ID: sess.ID, Format: "claude", File: path})
		svcLS := service.LocalLiveStatus(context.Background(), cfg, m, sess, []session.Session{sess})
		if appLS != nil || !svcLS.Empty() || m.screenCalls != 0 {
			t.Fatalf("stale managed viewer pane became live or scraped: app=%+v svc=%+v screens=%d", appLS, svcLS, m.screenCalls)
		}

		// With a live ManagedRun and matching viewer pane, both report waiting via hook without scraping.
		run := &broker.Info{ID: sess.ID, Harness: "claude", Format: "claude", RunID: "run-m2", PID: os.Getpid(), Started: now.Add(-time.Minute), Clients: []int{os.Getpid()}}
		pane.PID = os.Getpid()
		pane.SessionVerified = true
		m.inv.Panes = []mux.Pane{pane}
		m.inv.LiveSessions = map[string]mux.Pane{pane.SessionID: pane}
		sess.Managed = true
		sess.ManagedRun = run
		if err := state.WriteHook(sess.ID, "input"); err != nil {
			t.Fatal(err)
		}
		appWait := (App{mux: m}).computeReadLiveStatus(cfg, []session.Session{sess}, follow.Target{ID: sess.ID, Format: "claude", File: path})
		svcWait := service.LocalLiveStatus(context.Background(), cfg, m, sess, []session.Session{sess})
		if appWait == nil || !reflect.DeepEqual(*appWait, svcWait) || svcWait.Phase != "waiting_input" || m.screenCalls != 0 {
			t.Fatalf("live managed waiting mismatch: app=%+v svc=%+v screens=%d", appWait, svcWait, m.screenCalls)
		}
	})
}
