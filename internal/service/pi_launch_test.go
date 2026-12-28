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

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestPiLaunchCommand(t *testing.T) {
	cfg := config.Default()
	h, ok := lookupHarness(cfg.Harnesses, "pi")
	if !ok {
		t.Fatal("missing Pi harness")
	}
	for _, tc := range []struct {
		tmux, custom, track bool
		extra               string
	}{
		{true, false, true, "--no-mcp"},
		{false, false, false, "--no-mcp"},
		{true, true, false, "--no-mcp"},
		{true, false, false, "--no-extensions"},
	} {
		pi := h
		if tc.custom {
			pi.LaunchArgv = []string{"wrapper", "--session-id", "{newid}"}
		}
		opts := harness.LaunchPlanOptions{NewID: "10000000-0000-4000-8000-000000000001", Dir: t.TempDir(), Model: "my model", Args: []string{tc.extra}}
		launch, err := buildLaunchCommand(t.Context(), cfg, pi, opts, tc.tmux)
		if err != nil || launch.trackRoute != tc.track || launch.dir != opts.Dir {
			t.Fatalf("%+v: launch = %+v, %v", tc, launch, err)
		}
		for _, value := range []string{opts.NewID, opts.Model, tc.extra} {
			if !strings.Contains(launch.command, value) {
				t.Fatalf("%q lost %q", launch.command, value)
			}
		}
	}
}

func TestPiLaunchRejectsSessionOverride(t *testing.T) {
	cfg := config.Default()
	h, _ := lookupHarness(cfg.Harnesses, "pi")
	opts := harness.LaunchPlanOptions{NewID: "10000000-0000-4000-8000-000000000001", Dir: t.TempDir(), Args: []string{"--session=other"}}
	if launch, err := buildLaunchCommand(t.Context(), cfg, h, opts, true); err == nil || !strings.Contains(err.Error(), "ax attach") || launch.command != "" || launch.trackRoute {
		t.Fatalf("Pi launch redirected the selected Session: %+v, %v", launch, err)
	}
}

func TestPiBeforeFirstSave(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires a verifiable process birth token")
	}
	const id = "10000000-0000-4000-8000-000000000001"
	const next = "10000000-0000-4000-8000-000000000002"
	if err := live.StartDirect(id, pid, "pi --session-id "+id+" --extension /state/ax/pi-tui/route.ts"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	dir := t.TempDir()
	loc := mux.Location{Instance: "tmux::test", SessionID: "$1", WindowID: "@2", Window: "pi"}
	fm := &fakeMux{active: true, screens: map[string]string{"%9": "Pi terminal welcome"}, inv: mux.Inventory{Scope: "tmux:test", Complete: true}}
	route := func(active string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(axdir.State("pi-tui"), fmt.Sprint(pid)), []byte(id+"\t"+active), 0600); err != nil {
			t.Fatal(err)
		}
		fm.inv.Panes = []mux.Pane{{ID: "%9", Locator: "work:9.0", PID: pid, Agent: "pi", Cmd: "node", Tag: id, Cwd: dir, Location: loc}}
		mux.IdentifyPanes(fm.inv.Panes, cfg.Harnesses)
		fm.inv.Windows = map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{active}}}
	}
	var saved []session.Session
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return slices.Clone(saved) }})
	route(id)
	p, err := waitForRoutedLaunch(t.Context(), fm, id, "tmux::%9")
	if err != nil || p.ID != "%9" {
		t.Fatalf("expected verified launch: %+v, %v", p, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := waitForRoutedLaunch(ctx, fm, id, "%8"); !errors.Is(err, context.Canceled) {
		t.Fatalf("accepted the wrong pane: %v", err)
	}
	check := func() {
		t.Helper()
		rep, err := svc.BuildLocalReport(t.Context())
		if err != nil || len(rep.Sessions) != 1 || rep.Sessions[0].ID != id || rep.Sessions[0].State != state.Live {
			t.Fatalf("wrong relay Session: %+v, %v", rep.Sessions, err)
		}
		if !slices.ContainsFunc(rep.Locations, func(l wire.Location) bool {
			return l.WindowID == loc.WindowID && slices.Equal(l.Agents, []string{id})
		}) {
			t.Fatalf("lost Location: %+v", rep.Locations)
		}
	}
	check()
	if turns, err := svc.Turns(t.Context(), id, 24, false); err != nil || len(turns) != 0 {
		t.Fatalf("fresh Pi history = %+v, %v", turns, err)
	}
	attach := func() (AttachmentResult, error) {
		return svc.SaveSessionAttachment(t.Context(), id, "prompt.txt", "text/plain", []byte("first attachment"))
	}
	file, err := attach()
	if err != nil {
		t.Fatalf("first attachment: %v", err)
	}
	if data, err := os.ReadFile(file.Path); err != nil || string(data) != "first attachment" {
		t.Fatalf("wrong first attachment: %q, %v", data, err)
	}
	if err := svc.Touch(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: id, Text: "first", Enter: true, ResumeIfStopped: true}); err != nil || !slices.Equal(fm.sent, []string{"%9:first"}) || len(fm.opened) != 0 {
		t.Fatalf("first message: sent %v, opened %v, %v", fm.sent, fm.opened, err)
	}
	saved = []session.Session{{Details: session.Details{ID: id, Harness: "pi", Dir: dir}, Format: "pi", File: filepath.Join(dir, "pi.jsonl")}}
	if err := os.WriteFile(saved[0].File, []byte(`{"type":"message","message":{"role":"user","content":"first"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check()
	if turns, err := svc.Turns(t.Context(), id, 24, false); err != nil || len(turns) != 1 || turns[0].Text != "first" {
		t.Fatalf("saved Pi history = %+v, %v", turns, err)
	}
	// The original ID has no transcript, but /new has since saved a turn.
	// Never bind the original to that history via the old tmux launch tag.
	route(next)
	saved[0].ID = next
	if _, err := svc.Turns(t.Context(), id, 24, false); !errors.Is(err, ErrNotFound) || svc.CanonicalSessionKey(id) != id {
		t.Fatalf("stale launch followed /new: %v", err)
	}
	if _, err := attach(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted stale upload: %v", err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: id, Text: "stale"}); err == nil || len(fm.sent) != 1 {
		t.Fatalf("accepted stale input: %v, %v", fm.sent, err)
	}
}
