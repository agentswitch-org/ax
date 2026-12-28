package service

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func journalReport() wire.Report {
	return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{{
		Details:    session.Details{ID: "10000000-0000-4000-8000-000000000123", Harness: "omp"},
		Runtime:    state.Runtime{State: state.Live},
		ViewPaneID: "pane-0123456789abcdef01234567",
	}}}
}

func TestSelectedJournalHasNoControlRoute(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := t.Context()
	h := config.Host{Name: "peer", Transport: "ssh box", Shell: "posix"}
	cfg := config.Default()
	cfg.Hosts = []config.Host{h}
	m := &fakeMux{active: true}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		t.Fatal("observation triggered reindex")
		return nil
	}})
	defer setRemoteHostExec(func(context.Context, []string) ([]byte, error) {
		t.Error("observed selection reached SSH")
		return nil, nil
	})()
	peer := PeerSession(journalReport().Sessions[0], h.Name)
	local := peer
	local.Host = ""
	rows := []session.Session{peer, local}
	stops := svc.KillSelected(ctx, map[string]config.Host{h.Name: h}, rows)
	_, moves := svc.MoveSelected(ctx, cfg, rows, rows, mux.Location{SessionID: "$1"})
	for _, row := range rows {
		key := session.Key(row)
		deny := func(verb string, err error) {
			t.Helper()
			if !errors.Is(err, ErrObservedOnly) {
				t.Fatalf("%s %s: %v", verb, key, err)
			}
		}
		deny("stop", stops[key])
		deny("move", moves[key])
		deny("resume", CheckResume(config.Harness{}, row))
		deny("restore", remoteSessionResumeSupported(cfg, nil, row))
		_, _, err := SelectPermissions(cfg, row, "on", true, mux.Pane{}, nil)
		deny("select permissions", err)
		_, err = ChangePermissions(cfg, m, rows, row, "on", nil, nil)
		deny("change permissions", err)
		deny("stage relaunch", (PermissionChange{}).Stage(cfg, m, row, "relaunch"))
		batch := OpenBatch{Config: cfg, Mux: m, Sessions: rows}
		host := config.Host{}
		if row.Host != "" {
			host = h
			batch.Observed = OMPViews{row.ID: {NativeID: "pane-0123456789abcdef01234567"}}
		}
		deny("open window", OpenSessionWindow(cfg, m, row, host, mux.AgentPlacement{Agent: key}, mux.Location{}, "", true))
		for _, focus := range []bool{true, false} {
			batch.Focus = focus
			visit, err := batch.Visit(ctx, row)
			deny("visit", err)
			if visit.Action != SkipVisit {
				t.Fatalf("observation returned a handoff: %+v", visit)
			}
		}
		_, err = batch.Target(row, "")
		deny("target", err)
	}
	if len(m.opened)+len(m.placed)+len(m.focused)+len(m.closed) != 0 {
		t.Fatal("journal-only selection reached mux")
	}
	if failed := ArchiveSessions(ctx, nil, []ArchiveChange{{Session: local, Archived: true}}); len(failed) != 0 || !meta.Load(local.ID).Archived || meta.Load(session.Key(peer)).Archived {
		t.Fatalf("saved metadata crossed hosts: %v", failed)
	}
}

type resumeDestinationMux struct {
	fakeMux
	target string
}

func (m *resumeDestinationMux) ActiveMembers() []string { return []string{"tern", "rex"} }

func (m *resumeDestinationMux) Open(_, _, _, _, target string, _ bool) error {
	m.target = target
	return nil
}

func TestForegroundResumeDestination(t *testing.T) {
	for _, key := range []string{"TMUX", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:10000000-0000-4000-8000-000000000001")
	if mux.DetectedName() != "rex" {
		t.Skip("native caller detection unavailable")
	}
	cfg := config.Config{Muxes: []string{"tern", "rex"}}
	localRow := session.Session{Details: session.Details{ID: "saved", Harness: "omp"}}
	peerHost := config.Host{Name: "peer", Transport: "ssh box"}
	peerRow := session.Session{Details: session.Details{ID: "saved", Harness: "omp"}, Host: peerHost.Name}
	for _, tc := range []struct {
		name        string
		row         session.Session
		host        config.Host
		focus       bool
		group, want string
	}{
		{"local-fg-empty", localRow, config.Host{}, true, "", "rex::"},
		{"local-fg-group", localRow, config.Host{}, true, "review", "rex::review"},
		{"local-bg-group", localRow, config.Host{}, false, "review", "review"},
		{"local-bg-empty", localRow, config.Host{}, false, "", ""},
		{"local-fg-explicit-mux", localRow, config.Host{}, true, "tern::review", "tern::review"},
		{"peer-fg-empty", peerRow, peerHost, true, "", "rex::"},
		{"peer-fg-group", peerRow, peerHost, true, "review", "rex::review"},
		{"peer-bg-group", peerRow, peerHost, false, "review", "review"},
	} {
		// Peer test uses non-Rex DetectedName? No, DetectedName is rex, so
		// VisitRexSSH would claim it if called with real Rex. Use tmux caller
		// check? Wait: fakeMux is not a real rexMux, so VisitRexSSH fails
		// unless DetectedName != "rex". Check local here and peer under a
		// non-Rex/Tern caller below.
		if tc.row.Host != "" {
			continue
		}
		m := &resumeDestinationMux{target: "not opened"}
		if err := OpenSessionWindow(cfg, m, tc.row, tc.host, mux.AgentPlacement{Agent: session.Key(tc.row)}, mux.Location{}, tc.group, tc.focus); err != nil || m.target != tc.want {
			t.Fatalf("%s: focus=%t group=%q: opened %q, %v", tc.name, tc.focus, tc.group, m.target, err)
		}
	}
	// Verify peer foreground stopped resume also pins the calling container
	// (e.g. tmux caller in a composite muxes=["tern","tmux"]) while background
	// preserves mux_group.
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("REX_BLOCK", "")
	t.Setenv("TMUX", filepath.Join(t.TempDir(), "fake-tmux")+",999,0")
	t.Setenv("TMUX_PANE", "%1")
	if mux.DetectedName() != "tmux" {
		t.Skip("tmux caller detection unavailable")
	}
	tmuxCfg := config.Config{Muxes: []string{"tern", "tmux"}, Hosts: []config.Host{peerHost}}
	for _, tc := range []struct {
		focus       bool
		group, want string
	}{
		{true, "", "tmux::"},
		{true, "review", "tmux::review"},
		{false, "review", "review"},
	} {
		m := &tmuxCompositeResumeMux{target: "not opened"}
		if err := OpenSessionWindow(tmuxCfg, m, peerRow, peerHost, mux.AgentPlacement{Agent: session.Key(peerRow)}, mux.Location{}, tc.group, tc.focus); err != nil || m.target != tc.want {
			t.Fatalf("peer tmux focus=%t group=%q: opened %q, %v", tc.focus, tc.group, m.target, err)
		}
	}
}

type tmuxCompositeResumeMux struct {
	fakeMux
	target string
}

func (m *tmuxCompositeResumeMux) ActiveMembers() []string { return []string{"tern", "tmux"} }

func (m *tmuxCompositeResumeMux) Open(_, _, _, _, target string, _ bool) error {
	m.target = target
	return nil
}

func TestForegroundLaunchKeepsExplicitOwnerAndSSH(t *testing.T) {
	for _, key := range []string{"TMUX", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:10000000-0000-4000-8000-000000000001")
	if mux.DetectedName() != "rex" {
		t.Skip("native caller detection unavailable")
	}
	cfg := config.Config{Muxes: []string{"tern", "rex"}}
	for _, tc := range []struct{ harness, instance, want string }{
		{"claude", "", "rex::review"},
		{"claude", "tern::", "tern::review"},
		{"", "", "review"},
	} {
		m := &resumeDestinationMux{fakeMux: fakeMux{active: true}}
		err := LaunchInteractiveWindow(cfg, m, mux.Location{Instance: tc.instance}, "", "review", mux.AgentPlacement{Harness: tc.harness, Command: "fixture"})
		if err != nil || m.target != tc.want {
			t.Fatalf("%+v: target=%q err=%v", tc, m.target, err)
		}
	}
}

func checkObservedPeerControls(t *testing.T, svc *Service, key string) {
	t.Helper()
	ctx := t.Context()
	deny := func(verb string, err error) {
		t.Helper()
		if !errors.Is(err, ErrObservedOnly) {
			t.Fatalf("%s %s not denied by observed owner: %v", verb, key, err)
		}
	}
	deny("send", svc.Send(ctx, SendOptions{ID: key, Text: "message", Enter: true, ResumeIfStopped: true}))
	deny("interrupt", svc.Send(ctx, SendOptions{ID: key, Interrupt: true}))
	deny("resume", svc.Resume(ctx, ResumeOptions{ID: key, Yolo: true}))
	deny("kill", svc.Kill(ctx, key))
	deny("permissions", svc.SetPermissions(ctx, key, "on"))
	_, err := svc.PlanSessionTerminal(ctx, key, TerminalOptions{})
	deny("terminal", err)
}

func TestObservedPeerSSHEpochAndReadAccess(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := t.Context()
	h := config.Host{Name: "peer", Transport: "ssh box", Shell: "posix"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{h, {Name: "other", Transport: "ssh other"}}}
	report := journalReport()
	id := report.Sessions[0].ID
	key := h.Name + "/" + id
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { t.Error("local scan for peer operation"); return nil },
		FetchPeer:     func(context.Context, config.Host) (wire.Report, error) { return report, nil },
	})
	var calls []string
	defer setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		cmd := strings.Join(argv, " ")
		calls = append(calls, cmd)
		if strings.Contains(cmd, "'read'") {
			return []byte(`{"id":"` + id + `","turns":[{"role":"assistant","text":"saved"}]}`), nil
		}
		return nil, nil
	})()
	plan, err := svc.PlanSessionTerminal(ctx, key, TerminalOptions{Yolo: true})
	if err != nil {
		t.Fatal(err)
	}
	svc.refreshPeerAsync(h)
	svc.recordPeerLaunchAlias(h.Name, "launch", id, "ssh", nil, sshTargetKey(h))
	for _, selected := range []string{key, "peer/launch", "peer/10000000"} {
		checkObservedPeerControls(t, svc, selected)
	}
	if _, err := svc.FinalizeSessionTerminal(ctx, plan); !errors.Is(err, ErrObservedOnly) || len(calls) != 0 {
		t.Fatalf("stale SSH plan or control escaped: %v %v", err, calls)
	}
	if _, err := svc.Fork(ctx, ForkOptions{ID: "peer/" + report.Sessions[0].ViewPaneID}); !errors.Is(err, ErrInvalidInput) || len(calls) != 0 {
		t.Fatalf("raw pane fork reached transport: %v %v", err, calls)
	}
	turns, err := svc.Turns(ctx, key, 2, false)
	if err != nil || len(turns) != 1 || turns[0].Text != "saved" {
		t.Fatalf("history: %v %v", turns, err)
	}
	if _, err := svc.PlanSessionTerminal(ctx, "other/"+id, TerminalOptions{}); err != nil {
		t.Fatalf("unrelated peer inherited observation: %v", err)
	}
	cfg.Hosts[0].Transport = "ssh replacement"
	if _, err := svc.PlanSessionTerminal(ctx, key, TerminalOptions{}); err != nil {
		t.Fatalf("unrelated SSH endpoint inherited observation: %v", err)
	}
	cfg.Hosts[0] = h
	report.Sessions[0].ViewPaneID = ""
	svc.refreshPeerAsync(h)
	if plan, err := svc.PlanSessionTerminal(ctx, key, TerminalOptions{AttachOnly: true}); err != nil || plan.SessionID != key {
		t.Fatalf("new evidence did not replace observation: %v %+v", err, plan)
	}
	report = journalReport()
	svc.refreshPeerAsync(h)
	if err := svc.UpdateMeta(ctx, key, MetaPatch{AddLabels: []string{"team"}, Archived: BoolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || !strings.Contains(calls[1], "'tag' '"+id+"'") || !strings.Contains(calls[2], "'archive' '--force' '"+id+"'") {
		t.Fatalf("expected read, tag and archive only: %q", calls)
	}
}

func TestObservedPeerRelayEpoch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }})
	report := journalReport()
	id := report.Sessions[0].ID
	key := "peer/" + id
	conn := &peerlink.Conn{}
	remove, err := svc.ActivateRelayPeer("peer", "node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := svc.PlanSessionTerminal(t.Context(), key, TerminalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	svc.ApplyRelayReport("peer", conn, report)
	svc.recordPeerLaunchAlias("peer", "launch", id, "relay", conn, "")
	checkObservedPeerControls(t, svc, key)
	checkObservedPeerControls(t, svc, "peer/launch")
	if _, err := svc.OpenRelayPTY(t.Context(), plan, 80, 24); !errors.Is(err, ErrObservedOnly) {
		t.Fatalf("old PTY plan bypassed current report: %v", err)
	}
	remove()
	next := &peerlink.Conn{}
	remove, err = svc.ActivateRelayPeer("peer", "replacement", true, next, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer remove()
	svc.ApplyRelayReport("peer", conn, report)
	fresh, err := svc.PlanSessionTerminal(t.Context(), key, TerminalOptions{})
	if err != nil || fresh.peerRelayConn != next {
		t.Fatalf("replacement inherited stale relay observation: %v %+v", err, fresh)
	}
}

func TestOpenBatchTargetNeverAdoptsUntaggedCwdMatch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now()
	loc1 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@10", Window: "claude"}
	loc2 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@11", Window: "tagged"}
	untaggedRow := session.Session{Details: session.Details{ID: "untagged-sess", Harness: "claude", Dir: "/repo"}, Created: now}
	taggedRow := session.Session{Details: session.Details{ID: "tagged-sess", Harness: "claude", Dir: "/repo"}, Created: now}
	rows := []session.Session{untaggedRow, taggedRow}

	m := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope: "tmux:open-batch-safe-owner",
			Windows: map[string]mux.LocationRecord{
				loc1.Key(): {Location: loc1},
				loc2.Key(): {Location: loc2},
			},
			Panes: []mux.Pane{
				{ID: "%10", Location: loc1, Window: "@10", Locator: "work:1.0", Cmd: "claude", Start: "claude", Cwd: "/repo", PID: 100},
				{ID: "%11", Location: loc2, Window: "@11", Locator: "work:2.0", Tag: "tagged-sess", SessionID: "tagged-sess", SessionVerified: true, Cmd: "claude", Start: "claude", Cwd: "/repo", PID: 101},
			},
		},
	}
	batch := OpenBatch{Config: config.Default(), Mux: m, Sessions: rows, Focus: true}

	if target, err := batch.Target(untaggedRow, ""); err != nil || target != "" {
		t.Fatalf("untagged cwd+timestamp pane must not yield Location for saved Session: target=%q err=%v", target, err)
	}
	if focused, err := batch.FocusExisting(untaggedRow, ""); err != nil || focused || len(m.focused) != 0 {
		t.Fatalf("FocusExisting must not focus untagged pane: focused=%v err=%v calls=%v", focused, err, m.focused)
	}
	if target, err := batch.Target(taggedRow, ""); err != nil || target != "%11" {
		t.Fatalf("verified tagged route regressed: target=%q err=%v", target, err)
	}
}
