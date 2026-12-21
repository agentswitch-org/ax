//go:build unix

package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestOMPLaunchCannotAliasReplacement(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const launch = "10000000-0000-4000-8000-000000000003"
	const other = "10000000-0000-4000-8000-000000000004"
	release, err := live.ClaimOMP(launch)
	if err != nil {
		t.Fatal(err)
	}
	release()
	p := mux.Pane{ID: "%2", Locator: "fixture:1.0", Tag: launch, Agent: "claude", Cmd: "claude", SessionID: other, SessionVerified: true, Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Complete: true, Panes: []mux.Pane{p}, LiveSessions: map[string]mux.Pane{other: p}}}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return config.Default(), nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: other, Harness: "claude"}, File: "fixture.jsonl"}}
	}})
	if _, err := svc.Turns(t.Context(), launch, 10, false); !errors.Is(err, ErrNotFound) || svc.CanonicalSessionKey(launch) != launch {
		t.Fatalf("stale claim mapped to %q, err=%v", svc.CanonicalSessionKey(launch), err)
	}
	if svc.Send(t.Context(), SendOptions{ID: launch, Text: "wrong"}) == nil || svc.Kill(t.Context(), launch) == nil || len(m.sent)+len(m.closed) != 0 {
		t.Fatal("acted on the unrelated replacement Session")
	}
}

func TestOMPSendTracksActiveSessionNotLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const first = "10000000-0000-4000-8000-000000000001"
	const next = "10000000-0000-4000-8000-000000000002"
	root := axdir.State("omp-tui")
	cfg := config.Default()
	pid, second := os.Getpid(), os.Getppid()
	if live.ProcessStartedAt(pid).IsZero() || live.ProcessStartedAt(second).IsZero() {
		t.Skip("requires process birth tokens")
	}
	loc := mux.Location{Instance: "tmux:test", SessionID: "$1", WindowID: "@2"}
	m := &checkedSendFakeMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Complete: true}}}
	pane := func(id string, pid int) mux.Pane {
		return mux.Pane{ID: id, Locator: "fixture:" + id, PID: pid, Agent: "omp", Cmd: "omp", Cwd: root, Tag: first, Start: "omp --session-id " + first, SessionID: first, Location: loc}
	}
	m.inv.Panes = []mux.Pane{pane("%1", pid)}
	saved := []session.Session{{Details: session.Details{ID: first, Harness: "omp", Dir: root}, Format: "omp", File: filepath.Join(root, "saved.jsonl")}}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return slices.Clone(saved) }})
	send := func(id string) error {
		return svc.Send(t.Context(), SendOptions{ID: id, Text: "message", Enter: true, ResumeIfStopped: true})
	}
	report := func(pid int, active string) string {
		t.Helper()
		path := filepath.Join(root, fmt.Sprint(pid))
		if err := os.WriteFile(path, []byte(first+"\t"+active), 0600); err != nil {
			t.Fatal(err)
		}
		mux.IdentifyPanes(m.inv.Panes, cfg.Harnesses)
		return path
	}
	reject := func(id string) {
		t.Helper()
		before := len(m.sent)
		if err := send(id); err == nil || len(m.sent) != before || len(m.opened) != 0 {
			t.Fatalf("unverified send: err=%v sent=%v opened=%v", err, m.sent, m.opened)
		}
	}
	reject(first) // cwd, argv and tag alone
	report(pid, first)
	reject(first) // heartbeat without birth token
	if err := live.StartOMP(first, pid); err != nil {
		t.Fatal(err)
	}
	report(pid, first)
	if err := send(first); err != nil || !slices.Equal(m.sent, []string{"%1:message"}) {
		t.Fatalf("initial delivery: %v, %v", err, m.sent)
	}
	m.onSend = func() { report(pid, next) }
	reject(first) // switched between discovery and paste
	m.onSend = nil
	reject(first)
	if _, ok := live.Lookup(first); ok || live.Snapshot()[next].PID != pid {
		t.Fatal("/new left the original Session live")
	}
	if err := send(next); err != nil || len(m.sent) != 2 || m.sent[1] != "%1:message" {
		t.Fatalf("pre-save delivery after /new: %v, %v", err, m.sent)
	}
	if turns, err := svc.Turns(t.Context(), next, 5, false); err != nil || len(turns) != 0 {
		t.Fatalf("startup screen became history: %v, %v", turns, err)
	}
	if err := live.StartOMP(first, second); err != nil {
		t.Fatal(err)
	}
	m.inv.Panes = append(m.inv.Panes, pane("%2", second))
	report(second, first)
	if err := send(first); err != nil || m.sent[len(m.sent)-1] != "%2:message" {
		t.Fatalf("original resumed in sibling pane: %v, %v", err, m.sent)
	}
	if err := send(next); err != nil || m.sent[len(m.sent)-1] != "%1:message" {
		t.Fatalf("sibling stole new Session: %v, %v", err, m.sent)
	}
	report(second, next)
	reject(next) // conflicting reports, same Target
	path := report(second, first)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	reject(first)
	report(second, first)
	if err := os.WriteFile(path+".owner", []byte(first+"\tdirect:reused"), 0600); err != nil {
		t.Fatal(err)
	}
	reject(first)
}
