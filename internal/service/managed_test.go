//go:build darwin || linux

package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/wire"
)

func managedFixture(t *testing.T) (config.Config, string) {
	t.Helper()
	root := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	testcmd.OwnSupervisors(t)
	// Raw mode records the exact order of text, Enter and Ctrl-C. The
	// readiness file is created only after the harness owns the PTY.
	argv := []string{"/bin/sh", "-c", `stty raw -echo && echo "$AX_SESSION_ID" > ready && exec /bin/cat >> input`, "fixture"}
	h := config.Harness{Name: "fixture", Format: "fixture", LaunchArgv: append(slices.Clone(argv), "{newid}"), ResumeArgv: append(slices.Clone(argv), "{id}")}
	return config.Config{Harnesses: []config.Harness{h}, Mux: "auto"}, root
}

func awaitManagedFile(t *testing.T, path, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(path)
		if err == nil && string(data) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %q, %v; want %q", path, data, err, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestManagedHeadlessCapability(t *testing.T) {
	cfg, _ := managedFixture(t)
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }})
	var prev Snapshot
	for _, name := range []string{"auto", "none"} {
		cfg.Mux = name
		snap, err := svc.Snapshot(t.Context(), ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		var web struct {
			Headless *bool `json:"headless_launch"`
		}
		if err := json.Unmarshal(data, &web); err != nil || web.Headless == nil || *web.Headless != (name == "auto") || snap.MuxActive {
			t.Fatalf("%s snapshot does not distinguish headless launch from a gateway: %+v, %v", name, web, err)
		}
		if name == "none" && !slices.ContainsFunc(diffSnapshots(&prev, &snap), func(ev Event) bool {
			return ev.Snapshot != nil && !ev.Snapshot.HeadlessLaunch
		}) {
			t.Fatal("gateway policy change lost from live updates")
		}
		prev = snap
	}
}

func TestRunControlRechecksAfterSessionLock(t *testing.T) {
	cfg, dir := managedFixture(t)
	ctx := t.Context()
	const id = "20000000-0000-4000-8000-000000000051"
	start := func() broker.Info {
		t.Helper()
		info, err := broker.Start(ctx, broker.Spec{ID: id, Harness: "fixture", Dir: dir, Env: os.Environ(), Argv: []string{"/bin/cat"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
		return info
	}
	first := start()
	indexed := make(chan struct{}, 2)
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			indexed <- struct{}{}
			return []session.Session{{Details: session.Details{ID: id, Harness: "fixture"}, Managed: true, ManagedRunID: first.RunID}}
		},
		SetPermissions: func(context.Context, config.Config, mux.Multiplexer, session.Session, string) error {
			t.Error("stale selection reached permission handler")
			return nil
		},
	})
	unlock := svc.lockSession(id)
	done := make(chan error, 2)
	go func() { done <- svc.ControlRun(ctx, RunControl{SessionID: id, RunID: first.RunID, Action: "stop"}) }()
	go func() { done <- svc.SetPermissionsForRun(ctx, id, "on", &first.RunID) }()
	<-indexed
	<-indexed
	if err := broker.Stop(ctx, id, first.RunID); err != nil {
		t.Fatal(err)
	}
	next := start()
	unlock()
	for range 2 {
		if err := <-done; !errors.Is(err, ErrRunChanged) {
			t.Fatalf("stale action: %v", err)
		}
	}
	if info, ok := broker.Lookup(id); !ok || info.RunID != next.RunID {
		t.Fatal("replacement did not survive delayed actions")
	}
}

func TestManagedHeadlessActions(t *testing.T) {
	cfg, dir := managedFixture(t)
	ctx := t.Context()
	var permissions string
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		SetPermissions: func(_ context.Context, _ config.Config, _ mux.Multiplexer, s session.Session, mode string) error {
			if !s.Managed || s.ManagedRun == nil || s.ManagedRun.RunID != s.ManagedRunID {
				t.Fatal("permissions lost owner evidence")
			}
			permissions = s.ManagedRunID + ":" + mode
			return nil
		},
	})
	for _, opts := range []LaunchOptions{{Harness: "shell", Dir: dir}, {Harness: "fixture", Dir: dir, Target: "explicit"}, {Harness: "fixture", Dir: dir, Location: &TargetLocation{Session: "work"}}} {
		if _, err := svc.Launch(ctx, opts); !errors.Is(err, ErrNoMux) {
			t.Fatalf("accepted no-mux placement %+v: %v", opts, err)
		}
	}
	res, err := svc.Launch(ctx, LaunchOptions{Harness: "fixture", Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	info, ok := broker.Lookup(res.ID)
	if !ok || info.RunID == "" {
		t.Fatalf("missing supervisor: %+v", res)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), res.ID, info.RunID) })
	awaitManagedFile(t, filepath.Join(dir, "ready"), res.ID+"\n")
	if res.Location != nil || res.PaneID != "" || len(info.Clients) != 0 {
		t.Fatalf("invented a Location or viewer: %+v %+v", res, info)
	}
	rep, err := svc.BuildLocalReport(ctx)
	if err != nil || len(rep.Sessions) != 1 || !rep.Sessions[0].Managed || rep.Sessions[0].ManagedRunID != info.RunID || rep.Sessions[0].State != state.Live || len(rep.Locations) != 0 {
		t.Fatalf("headless report: %+v, %v", rep, err)
	}
	if turns, err := svc.Turns(ctx, res.ID, 10, true); err != nil || len(turns) != 0 {
		t.Fatalf("pre-history turns: %v, %v", turns, err)
	}
	if _, err := svc.SaveSessionAttachment(ctx, res.ID, "prompt.txt", "text/plain", []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := svc.Resume(ctx, ResumeOptions{ID: res.ID, NoFocus: true}); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []string{"", "expired"} {
		if err := svc.SetPermissionsForRun(ctx, res.ID, "off", &stale); !errors.Is(err, ErrManagedChanged) || permissions != "" {
			t.Fatalf("stale selection %q changed permissions: %v", stale, err)
		}
	}
	if err := svc.SetPermissions(ctx, res.ID, "off"); err != nil || permissions != info.RunID+":off" {
		t.Fatalf("permission toggle on wrong run: %q, %v", permissions, err)
	}
	send := SendOptions{ID: res.ID, RequestID: "20000000-0000-4000-8000-000000000001", Text: "first", Enter: true, ResumeIfStopped: true}
	for _, input := range []SendOptions{send, send, {ID: res.ID, Text: "draft"}, {ID: res.ID, Interrupt: true, Enter: true}, {ID: res.ID, Text: "last", Enter: true}} {
		if err := svc.Send(ctx, input); err != nil {
			t.Fatal(err)
		}
	}
	send.Text = "conflicting input"
	if err := svc.Send(ctx, send); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("reused receipt accepted: %v", err)
	}
	awaitManagedFile(t, filepath.Join(dir, "input"), "first\rdraft\x03last\r")
	if err := svc.Kill(ctx, res.ID); err != nil {
		t.Fatal(err)
	}
	if _, live := broker.Lookup(res.ID); live {
		t.Fatal("managed stop left the process live")
	}
}

func TestManagedStoppedResumeAndGateway(t *testing.T) {
	cfg, dir := managedFixture(t)
	cfg.Mux = "none"
	ctx := t.Context()
	const id = "20000000-0000-4000-8000-000000000002"
	row := session.Session{Details: session.Details{ID: id, Dir: dir, Harness: "fixture"}, Format: "fixture"}
	opts := Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }}
	gateway := New(opts)
	if _, err := gateway.Launch(ctx, LaunchOptions{Harness: "fixture", Dir: dir}); !errors.Is(err, ErrNoMux) {
		t.Fatalf("gateway allowed local launch: %v", err)
	}
	if err := gateway.Resume(ctx, ResumeOptions{ID: id}); !errors.Is(err, ErrNoMux) {
		t.Fatalf("gateway allowed local resume: %v", err)
	}
	if err := gateway.Send(ctx, SendOptions{ID: id, Text: "blocked", Enter: true, ResumeIfStopped: true}); !errors.Is(err, ErrNoMux) {
		t.Fatalf("gateway allowed implicit launch: %v", err)
	}
	opts.AllowHeadless = true
	svc := New(opts)
	if err := svc.Resume(ctx, ResumeOptions{ID: id, NoFocus: true}); err != nil {
		t.Fatal(err)
	}
	info, ok := broker.Lookup(id)
	if !ok {
		t.Fatal("saved Session did not resume")
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
	awaitManagedFile(t, filepath.Join(dir, "ready"), id+"\n")
	// A previously observed generation must never redirect to the current
	// process, even with a matching Session ID, harness and mux tag.
	row.Managed, row.ManagedRunID = true, "previous-run"
	if err := svc.Send(ctx, SendOptions{ID: id, RunID: info.RunID, Text: "bypass", Enter: true}); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("pin bypassed selected generation: %v", err)
	}
	if svc.Send(ctx, SendOptions{ID: id, Text: "wrong", Enter: true, ResumeIfStopped: true}) == nil || svc.Kill(ctx, id) == nil || svc.Resume(ctx, ResumeOptions{ID: id}) == nil {
		t.Fatal("stale generation accepted")
	}
	if _, err := svc.SaveSessionAttachment(ctx, id, "stale.txt", "text/plain", []byte("wrong")); err == nil {
		t.Fatal("staged media for a replaced generation")
	}
	row.ManagedRunID = info.RunID
	if err := svc.Send(ctx, SendOptions{ID: id, Text: "current", Enter: true}); err != nil {
		t.Fatal(err)
	}
	awaitManagedFile(t, filepath.Join(dir, "input"), "current\r")
}

func TestManagedVisitUsesSelectedOwnerNotDisplayAlias(t *testing.T) {
	cfg, root := managedFixture(t)
	cfg.Mux = "none"
	info, err := broker.Start(t.Context(), broker.Spec{ID: "visit", Harness: "omp", Dir: root, Env: os.Environ(), Argv: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), info.ID, info.RunID)
	row := session.Session{Details: session.Details{ID: info.ID, Harness: info.Harness}, Managed: true, ManagedRun: &info, ManagedRunID: info.RunID}
	m := &fakeMux{active: true}
	b := OpenBatch{Config: cfg, Mux: m, Observed: OMPViews{info.ID: {NativeID: "pane-0123456789abcdef01234567", owner: "tern"}}, Focus: true}
	visit, err := b.Visit(t.Context(), row)
	if err != nil || visit.Action != AttachViewer || visit.Row.ID != row.ID || visit.Row.ManagedRunID != info.RunID || visit.Row.ManagedRun != nil {
		t.Fatalf("managed selection lost to stale display: %+v, %v", visit, err)
	}
	cfg.Mux = "rex"
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
	checkRefusal := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "ax attach ID") {
			t.Fatalf("expected interactive attachment guidance, got %v", err)
		}
	}
	for _, active := range []bool{true, false} {
		m.active = active
		checkRefusal(svc.Focus(t.Context(), row.ID))
		checkRefusal(svc.Resume(t.Context(), ResumeOptions{ID: row.ID}))
		if err := svc.Resume(t.Context(), ResumeOptions{ID: row.ID, NoFocus: true}); err != nil {
			t.Fatal(err)
		}
	}
	m.active = true
	target := TargetLocation{Instance: "rex:fixture", SessionID: "session:a", WindowID: "window:a"}
	_, err = svc.LocalRelayLocation(t.Context(), peerlink.MethodRexLocation, peerlink.LocationReq{
		Verb: "focus-session", Value: row.ID, Location: *toPeerLinkLocation(&target, ""),
	})
	checkRefusal(err)
	if err := svc.Resume(t.Context(), ResumeOptions{ID: row.ID, NoFocus: true, Target: "other"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("live resume accepted an implicit move: %v", err)
	}
	if got, ok := broker.Lookup(row.ID); !ok || got.PID != info.PID || got.RunID != info.RunID || len(got.Clients) != 0 {
		t.Fatalf("noninteractive request changed the run: %+v", got)
	}
	row.ManagedRunID = "old"
	if v, err := b.Visit(t.Context(), row); !errors.Is(err, ErrManagedChanged) || v.Action != SkipVisit {
		t.Fatalf("stale pin escaped: %+v, %v", v, err)
	}
	wrong := info
	wrong.ID = "other"
	row.ManagedRunID, row.ManagedRun = info.RunID, &wrong
	if v, err := b.Visit(t.Context(), row); !errors.Is(err, ErrManagedChanged) || v.Action != SkipVisit {
		t.Fatalf("another conversation on the same run authorized a visit: %+v, %v", v, err)
	}
	row.ManagedRun = &info
	row.ManagedRunID, row.ObservedOnly = info.RunID, true
	if v, err := b.Visit(t.Context(), row); !errors.Is(err, ErrObservedOnly) || v.Action != SkipVisit {
		t.Fatalf("display-only census entry acquired control: %+v, %v", v, err)
	}
	if len(m.opened)+len(m.focused)+len(m.sent)+len(m.closed) != 0 {
		t.Fatal("managed visit reached the mux")
	}
}

func TestManagedPeerFocusRequiresAttachment(t *testing.T) {
	cfg, _ := managedFixture(t)
	host := config.Host{Name: "ssh-peer", Transport: "ssh fixture", Shell: "posix"}
	cfg.Hosts = []config.Host{host}
	rep := wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{{
		Details: session.Details{ID: "shared", Harness: "fixture"}, Managed: true,
		Runtime: state.Runtime{State: state.Live, ManagedRunID: "generation"},
	}}}
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return rep, nil }})
	defer setRemoteHostExec(func(context.Context, []string) ([]byte, error) {
		t.Fatal("managed focus reached SSH")
		return nil, nil
	})()
	svc.refreshPeerAsync(host)
	conn := &peerlink.Conn{}
	unregister, err := svc.ActivateRelayPeer("relay-peer", "node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	svc.ApplyRelayReport("relay-peer", conn, rep)
	ctx := t.Context()
	for _, key := range []string{"relay-peer/shared", "ssh-peer/shared"} {
		for _, err := range []error{svc.Focus(ctx, key), svc.Resume(ctx, ResumeOptions{ID: key})} {
			if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "ax attach host/ID") {
				t.Fatalf("%s: expected attachment guidance, got %v", key, err)
			}
		}
	}
}

func TestManagedTargetReports(t *testing.T) {
	cfg, dir := managedFixture(t)
	const id = "20000000-0000-4000-8000-000000000003"
	run := broker.Info{ID: id, Harness: "fixture", RunID: "generation", PID: os.Getpid(), Clients: []int{111, 222}, Dir: dir, Started: time.Now()}
	row := session.Session{Details: session.Details{ID: id, Dir: dir, Harness: run.Harness}, Format: "fixture", Managed: true, ManagedRun: &run, ManagedRunID: run.RunID}
	inv := mux.Inventory{Complete: true, Scope: "tmux:managed-test", Windows: map[string]mux.LocationRecord{}, LiveSessions: map[string]mux.Pane{}}
	var keys []string
	for i, pid := range run.Clients {
		win := []string{"@1", "@2"}[i]
		loc := mux.Location{Instance: "tmux:managed-test", SessionID: "$1", Session: "work", WindowID: win, Window: win}
		p := mux.Pane{ID: "%" + win[1:], PID: pid, Location: loc, Locator: "work:" + win, Agent: run.Harness, Cmd: "ax", SessionID: id, Managed: true, SessionVerified: true}
		inv.Panes = append(inv.Panes, p)
		inv.Windows[loc.Key()] = mux.LocationRecord{Location: loc, Agents: []string{id}}
		inv.LiveSessions[id] = p
		keys = append(keys, loc.Key())
	}
	fm := &fakeMux{active: true, inv: inv}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
	fm.inv.Origin, fm.inv.OriginPane = inv.Panes[1].Location, inv.Panes[1].ID
	for _, key := range keys {
		snap, err := svc.Snapshot(t.Context(), ListOptions{LocationKey: key})
		if err != nil || len(snap.Sessions) != 1 || snap.Sessions[0].LocationKey != key || !slices.Equal(snap.Sessions[0].LocationKeys, keys) || len(snap.managedPanes) != 2 {
			t.Fatalf("Location %q: %+v, %v", key, snap.Sessions, err)
		}
		if snap.Sessions[0].PreferredLocationKey != keys[0] {
			t.Fatalf("explicit scope changed preference: %+v", snap.Sessions[0])
		}
	}
	rep, err := svc.BuildLocalReport(t.Context())
	if err != nil || len(rep.Sessions) != 1 || !slices.Equal(rep.Sessions[0].LocationKeys, keys) || rep.Sessions[0].PreferredLocationKey != keys[0] {
		t.Fatalf("local report: %+v, %v", rep, err)
	}
	rows, rt, locs := unpackPeerReport("peer", rep)
	if len(rows) != 1 || !rows[0].Managed || rows[0].ManagedRunID != run.RunID || rt["peer/"+id].ManagedRunID != run.RunID || len(locs) != 2 {
		t.Fatalf("peer projection: %+v %+v %+v", rows, rt, locs)
	}
	if rows[0].PeerTarget == nil || rows[0].PeerTarget.Key != "peer::"+keys[0] {
		t.Fatalf("lost host-qualified preferred Location: %+v", rows[0].PeerTarget)
	}
	rep.Sessions[0].PreferredLocationKey = "gone"
	stale, _, _ := unpackPeerReport("peer", rep)
	if stale[0].PeerTarget != nil {
		t.Fatal("stale peer preference became a Location")
	}
	for _, loc := range locs {
		if !slices.Equal(loc.Agents, []string{"peer/" + id}) {
			t.Fatalf("missing viewer at %q: %+v", loc.Key, loc.Agents)
		}
	}
}
