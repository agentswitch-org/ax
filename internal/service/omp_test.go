//go:build unix

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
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
	for _, state := range []string{os.Getenv("XDG_STATE_HOME"), t.TempDir()} {
		t.Setenv("XDG_STATE_HOME", state)
		if _, err := svc.Turns(t.Context(), launch, 10, false); !errors.Is(err, ErrNotFound) || svc.CanonicalSessionKey(launch) != launch {
			t.Fatalf("stale claim mapped to %q, err=%v", svc.CanonicalSessionKey(launch), err)
		}
		if svc.Send(t.Context(), SendOptions{ID: launch, Text: "wrong"}) == nil || svc.Kill(t.Context(), launch) == nil || len(m.sent)+len(m.closed) != 0 {
			t.Fatal("acted on the unrelated replacement Session")
		}
	}
}

type ompOpeningMux struct {
	fakeMux
	cancel context.CancelFunc
}

func (m *ompOpeningMux) Open(dir, title, cmd, id, target string, focus bool) error {
	// The mux has accepted placement but the child has not yet taken its lease.
	m.cancel()
	return m.fakeMux.Open(dir, title, cmd, id, target, focus)
}

func TestOMPResumeRequiresConfirmationAfterPlacement(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "omp"), []byte("#!/bin/sh\necho '{\"held\":[],\"unknown\":[]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const id = "10000000-0000-4000-8000-000000000005"
	file := filepath.Join(root, "saved.jsonl")
	if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"type":"session","id":%q}`, id)), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tmux", nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &ompOpeningMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Complete: true}}, cancel: cancel}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "omp", Dir: root}, Format: "omp", File: file}}
	}})
	if err := svc.Resume(ctx, ResumeOptions{ID: id, NoFocus: true}); !errors.Is(err, context.Canceled) || len(m.opened) != 1 {
		t.Fatalf("expected one placement and no confirmed resume, got %v, %v", m.opened, err)
	}
}

func TestOMPForkRequiresConfirmationAfterPlacement(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "omp"), []byte("#!/bin/sh\necho '{\"held\":[],\"unknown\":[]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const id = "10000000-0000-4000-8000-000000000042"
	file := filepath.Join(root, "source.jsonl")
	if err := os.WriteFile(file, []byte(`{"type":"session","version":3,"id":"`+id+`"}
{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"original"}}
`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tern", nil
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Name == "omp" {
			cfg.Harnesses[i].Stores = []config.Store{{Glob: filepath.Join(root, "store", "sessions", "*", "*.jsonl")}}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &ompOpeningMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: "tern:test", Complete: true}}, cancel: cancel}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "pi", Dir: root}, Format: "pi", File: file}}
	}})
	res, err := svc.Fork(ctx, ForkOptions{ID: id, Harness: "omp", Name: "copy"})
	if err != nil || res.ID == "" || res.ID == id || res.Launched || res.LaunchError != context.Canceled.Error() || len(m.opened) != 1 {
		t.Fatalf("expected one saved fork and unconfirmed launch: %+v, %v, %v", res, err, m.opened)
	}
}

func TestOMPVersionedPreSaveLaunchAndSend(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "10000000-0000-4000-8000-000000000006"
	root := axdir.State("omp-tui")
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires process birth tokens")
	}
	if err := live.StartOMP(id, pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, fmt.Sprint(pid)), []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	loc := mux.Location{Instance: "1:2", SessionID: "$1", WindowID: "@1"}
	p := mux.Pane{ID: "%9", Locator: "work:1.0", Location: loc, Cmd: "19.8.6", PID: pid, Agent: "omp", Tag: id}
	m := &checkedSendFakeMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Complete: true,
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, Panes: []mux.Pane{p}}}}
	mux.IdentifyPanes(m.inv.Panes, cfg.Harnesses)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if got, err := waitForRoutedLaunch(ctx, m, id, p.ID); err != nil || got.PID != pid {
		t.Fatalf("detached launch: %+v %v", got, err)
	}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return nil }})
	snap, err := svc.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil || len(snap.Sessions) != 1 || snap.Sessions[0].ID != id || snap.Sessions[0].State != state.Live {
		t.Fatalf("pre-save snapshot: %+v %v", snap.Sessions, err)
	}
	query, err := svc.AXQL(ctx, AXQLRequest{Query: "SELECT id, location_id, live FROM sessions"}, false)
	if err != nil || len(query.Rows) != 1 || query.Keys[0] != id || query.Rows[0][0] != id || query.Rows[0][1] != AXQLLocationKey("", loc.Key()) || query.Rows[0][2] != true {
		t.Fatalf("query lost pre-save identity: %+v %v", query, err)
	}
	if _, err := svc.AXQL(ctx, AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = '" + id + "'"}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("pre-save alias became a saved Session: %v", err)
	}
	got, err := svc.Inspect(ctx, id, InspectOptions{Stage: true})
	if err != nil || !slices.Equal(got.LocationKeys, []string{loc.Key()}) || !got.Capabilities.Send || !got.Capabilities.Interrupt || got.Capabilities.Stage {
		t.Fatalf("verified OMP route lost input: %+v %v", got, err)
	}
	if err := svc.Send(ctx, SendOptions{ID: id, Text: "message", Enter: true, ResumeIfStopped: true}); err != nil || !slices.Equal(m.sent, []string{"%9:message"}) || len(m.opened) != 0 {
		t.Fatalf("pre-save send: %v sent=%v opened=%v", err, m.sent, m.opened)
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

func TestOMPLaunchCommandSupportsTernAndTmux(t *testing.T) {
	cfg := config.Default()
	h, ok := lookupHarness(cfg.Harnesses, "omp")
	if !ok {
		t.Fatal("missing omp harness")
	}
	for _, tc := range []struct {
		name          string
		supportsRoute bool
		extra         []string
		wantTrack     bool
		wantManaged   bool
	}{
		{"tmux or tern interactive", true, nil, true, true},
		{"non-routed backend", false, nil, false, true},
		{"prompt in routed Location", true, []string{"serve"}, true, true},
		{"prompt in non-routed Location", false, []string{"export"}, false, true},
		{"no-tools disables route", true, []string{"--no-tools"}, false, true},
		{"print disables route", true, []string{"--print"}, false, false},
		{"utility disables route", true, []string{"session", "lease", "--json"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := harness.LaunchPlanOptions{NewID: "10000000-0000-4000-8000-000000000010", Dir: t.TempDir(), Args: tc.extra}
			launch, err := buildLaunchCommand(t.Context(), cfg, h, opts, tc.supportsRoute)
			if err != nil {
				t.Fatal(err)
			}
			if launch.trackRoute != tc.wantTrack {
				t.Fatalf("trackRoute = %v, want %v", launch.trackRoute, tc.wantTrack)
			}
			if broker.Available() {
				if strings.Contains(launch.command, "__ax_run") != tc.wantManaged {
					t.Fatalf("wrong supervision for service launch: %q", launch.command)
				}
				plan, err := PlanInteractiveLaunch(cfg, h, opts, true)
				if err != nil || plan.Managed() != tc.wantManaged {
					t.Fatalf("wrong supervision for picker launch: %q, %v", plan.Argv, err)
				}
			} else if tc.wantTrack && !strings.Contains(launch.command, "__ax_omp_launch") {
				t.Fatalf("interactive omp launch lost wrapper: %q", launch.command)
			}
		})
	}
}

func TestOMPResumeRequiresConfirmationOnTern(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(root, "omp"), []byte("#!/bin/sh\necho '{\"held\":[],\"unknown\":[]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const id = "10000000-0000-4000-8000-000000000011"
	file := filepath.Join(root, "saved.jsonl")
	if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"type":"session","id":%q}`, id)), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tern", nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	m := &ompOpeningMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: "tern:test", Complete: true}}, cancel: cancel}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "omp", Dir: root}, Format: "omp", File: file}}
	}})
	if err := svc.Resume(ctx, ResumeOptions{ID: id, NoFocus: true}); !errors.Is(err, context.Canceled) || len(m.opened) != 1 {
		t.Fatalf("expected one Tern placement and route confirmation wait, got %v, %v", m.opened, err)
	}
}

func TestOMPTernAndTmuxCompositeVerification(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	pidTern, pidTmux := os.Getpid(), os.Getppid()
	if live.ProcessStartedAt(pidTern).IsZero() || live.ProcessStartedAt(pidTmux).IsZero() {
		t.Skip("requires process birth tokens")
	}
	const (
		ternLaunch = "10000000-0000-4000-8000-000000000021"
		ternNext   = "10000000-0000-4000-8000-000000000022"
		tmuxID     = "10000000-0000-4000-8000-000000000023"
	)
	root := axdir.State("omp-tui")
	cfg := config.Default()
	ternLoc := mux.Location{Instance: "tern::tern:win1", SessionID: "1", Session: "main", WindowID: "2", Window: "omp-tern"}
	tmuxLoc := mux.Location{Instance: "tmux::100:200", SessionID: "$1", Session: "work", WindowID: "@2", Window: "omp-tmux"}
	m := &checkedSendFakeMux{fakeMux: fakeMux{
		active:  true,
		screens: map[string]string{"tern::tern:win1-3": "OMP startup banner"},
		inv: mux.Inventory{
			Scope:    "composite:tern+tmux",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				ternLoc.Key(): {Location: ternLoc},
				tmuxLoc.Key(): {Location: tmuxLoc},
			},
		},
	}}
	if err := live.StartOMP(ternLaunch, pidTern); err != nil {
		t.Fatal(err)
	}
	if err := live.StartOMP(tmuxID, pidTmux); err != nil {
		t.Fatal(err)
	}
	writeReport := func(pid int, launch, active string) string {
		t.Helper()
		p := filepath.Join(root, fmt.Sprint(pid))
		if err := os.WriteFile(p, []byte(launch+"\t"+active), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	refreshPanes := func() {
		m.inv.Panes = []mux.Pane{
			{ID: "tern::tern:win1-3", Locator: "tern:tern:win1-3", PID: pidTern, Agent: "omp", Cmd: "omp", Cwd: root, Location: ternLoc},
			{ID: "tmux::%5", Locator: "tmux:work:1.0", PID: pidTmux, Agent: "omp", Cmd: "omp", Cwd: root, Tag: tmuxID, Location: tmuxLoc},
		}
		mux.IdentifyPanes(m.inv.Panes, cfg.Harnesses)
	}
	writeReport(pidTern, ternLaunch, ternNext)
	writeReport(pidTmux, tmuxID, tmuxID)
	refreshPanes()

	saved := []session.Session{
		{Details: session.Details{ID: tmuxID, Harness: "omp", Dir: root}, Format: "omp", File: filepath.Join(root, "tmux.jsonl")},
	}
	svc := New(Options{
		Mux:           m,
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return slices.Clone(saved) },
	})

	// Pre-save /new OMP Session on Tern is promoted in Snapshot and returns empty turns (not startup screen).
	snap, err := svc.Snapshot(t.Context(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var gotTern, gotTmux *SessionView
	for i := range snap.Sessions {
		switch snap.Sessions[i].ID {
		case ternNext:
			gotTern = &snap.Sessions[i]
		case tmuxID:
			gotTmux = &snap.Sessions[i]
		}
	}
	if gotTern == nil || gotTern.Format != "omp" || gotTern.State != state.Live || gotTern.LocationKey != ternLoc.Key() {
		t.Fatalf("missing verified pre-save Tern omp Session: %+v (all=%+v)", gotTern, snap.Sessions)
	}
	if gotTmux == nil || gotTmux.State != state.Live || gotTmux.LocationKey != tmuxLoc.Key() {
		t.Fatalf("missing verified tmux omp Session: %+v", gotTmux)
	}
	report, err := svc.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, runtimes, targets := unpackPeerReport("mac", report)
	if runtimes["mac/"+ternNext].State != state.Live || !slices.ContainsFunc(targets, func(target LocationView) bool {
		return target.Instance == "mac::"+ternLoc.Instance && target.WindowID == ternLoc.WindowID &&
			slices.Equal(target.Agents, []string{"mac/" + ternNext})
	}) {
		t.Fatalf("gateway lost current Tern omp Session: %+v, %+v", runtimes, targets)
	}
	if turns, err := svc.Turns(t.Context(), ternNext, 5, false); err != nil || len(turns) != 0 {
		t.Fatalf("pre-save Tern omp turns = %+v, %v", turns, err)
	}
	if _, err := svc.Turns(t.Context(), ternLaunch, 5, false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale Tern omp launch ID resolved turns: %v", err)
	}
	if err := svc.Touch(t.Context(), ternNext); err != nil {
		t.Fatalf("Touch pre-save Tern omp: %v", err)
	}

	// Both verified Sessions receive input through the composite without auto-resume.
	if err := svc.Send(t.Context(), SendOptions{ID: tmuxID, Text: "to-tmux", Enter: true}); err != nil || !slices.Equal(m.sent, []string{"tmux::%5:to-tmux"}) {
		t.Fatalf("tmux omp send in composite: err=%v sent=%v", err, m.sent)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: ternNext, Text: "to-tern", Enter: true, ResumeIfStopped: true}); err != nil || !slices.Equal(m.sent, []string{"tmux::%5:to-tmux", "tern::tern:win1-3:to-tern"}) || len(m.opened) != 0 {
		t.Fatalf("Tern omp send: err=%v sent=%v opened=%v", err, m.sent, m.opened)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: ternLaunch, Text: "stale", Enter: true, ResumeIfStopped: true}); err == nil || len(m.opened) != 0 {
		t.Fatalf("stale Tern omp launch send should fail without resume: err=%v opened=%v", err, m.opened)
	}

	// Expired Tern OMP route cannot be killed or sent to.
	p := writeReport(pidTern, ternLaunch, ternNext)
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	refreshPanes()
	if err := svc.Kill(t.Context(), ternNext); err == nil || len(m.closed) != 0 {
		t.Fatalf("expired Tern omp kill acted on pane: err=%v closed=%v", err, m.closed)
	}
}

func TestPiWaitForRouteOnTernPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	const id = "10000000-0000-4000-8000-000000000031"
	cfg := config.Default()
	loc := mux.Location{Instance: "tern::tern:win1", SessionID: "1", WindowID: "2"}
	m := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "composite:tern+tmux",
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes: []mux.Pane{{
				ID:        "tern::tern:win1-3",
				Locator:   "tern:tern:win1-3",
				PID:       os.Getpid(),
				Cmd:       "pi",
				Tag:       id,
				SessionID: id,
				Location:  loc,
			}},
		},
	}
	sessions := []session.Session{{Details: session.Details{ID: id, Harness: "pi"}, Format: "pi"}}
	err := deliverPaneInput(cfg, m, sessions, id, SendOptions{ID: id, Text: "hi", Enter: true, waitForPi: true}, nil)
	if !errors.Is(err, ErrNotFound) || len(m.sent) != 0 {
		t.Fatalf("expected waitForPi to wait on unverified Tern pane, got err=%v sent=%v", err, m.sent)
	}
}
