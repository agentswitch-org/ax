package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestRemoteHostCheckBrowseDirsAndLaunch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "offline-box") {
			return nil, errors.New("ssh: connect to host offline-box: Connection refused")
		}
		if strings.Contains(joined, "list") && strings.Contains(joined, "--json") {
			rep := wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Capability: &wire.Capability{
					OS:        "linux",
					Shell:     "sh -c",
					Harnesses: []string{"claude", "codex", "antigravity"},
				},
				Sessions: []wire.Session{
					{Details: session.Details{ID: "r1", Harness: "codex", Dir: "/home/agent/src/demo-api"}},
				},
			}
			return json.Marshal(rep)
		}
		if strings.Contains(joined, "new") && strings.Contains(joined, "--detach") {
			return json.Marshal(LaunchResult{
				ID:      "rem-launched-1",
				Harness: "codex",
				Dir:     "/home/agent/src/demo-api",
				Location: &TargetLocation{
					Instance:  "tmux:default",
					SessionID: "$4",
					Session:   "ax",
					WindowID:  "@9",
					Window:    "codex:demo-api",
				},
			})
		}
		if strings.Contains(joined, "/does/not/exist") {
			return []byte("HOME:/home/agent\nEXISTS:0\nPREFIX:/does/not\n"), nil
		}
		return []byte("HOME:/home/agent\nEXISTS:1\nPREFIX:/home/agent/src/demo-api\nDIR:/home/agent/src/demo-api/cmd\nDIR:/home/agent/src/demo-api/internal\n"), nil
	}))

	cfg := config.Default()
	cfg.Hosts = []config.Host{
		{Name: "worker-a", Transport: "ssh -t worker-a", Shell: "posix", Ax: "/home/agent/.local/bin/ax"},
		{Name: "offline-box", Transport: "ssh offline-box", Shell: "posix"},
	}
	fm := &fakeMux{active: true}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion}, nil
		},
	})

	// 1. CheckHost verifies remote connectivity, harnesses, home, and recent dirs.
	chk, err := svc.CheckHost(context.Background(), "worker-a")
	if err != nil {
		t.Fatalf("CheckHost(worker-a): %v", err)
	}
	if !chk.Online || chk.OS != "linux" || chk.Home != "/home/agent" || len(chk.RecentDirs) != 1 || chk.RecentDirs[0] != "/home/agent/src/demo-api" {
		t.Fatalf("unexpected CheckHost result: %+v", chk)
	}
	if dirs := chk.RecentDirsByHarness["codex"]; len(dirs) != 1 || dirs[0] != "/home/agent/src/demo-api" {
		t.Fatalf("CheckHost RecentDirsByHarness[codex] = %v, want [/home/agent/src/demo-api]", dirs)
	}
	if len(chk.RecentDirsByHarness["pi"]) != 0 {
		t.Fatalf("CheckHost RecentDirsByHarness[pi] = %v, want empty", chk.RecentDirsByHarness["pi"])
	}

	off, err := svc.CheckHost(context.Background(), "offline-box")
	if err != nil {
		t.Fatalf("CheckHost(offline-box) returned err: %v", err)
	}
	if off.Online || off.Error == "" {
		t.Fatalf("expected offline result, got %+v", off)
	}

	// 2. BrowseHostDirs inspects the remote machine, not the local filesystem.
	dirsRes, err := svc.BrowseHostDirs(context.Background(), "worker-a", "/home/agent/src/demo-api")
	if err != nil {
		t.Fatalf("BrowseHostDirs(worker-a): %v", err)
	}
	if !dirsRes.Online || !dirsRes.Exists || len(dirsRes.Dirs) != 2 || dirsRes.Dirs[0] != "/home/agent/src/demo-api/cmd" {
		t.Fatalf("unexpected BrowseHostDirs result: %+v", dirsRes)
	}

	// 3. Launch rejects a missing remote directory BEFORE modifying local mux.
	if _, err := svc.Launch(context.Background(), LaunchOptions{
		Host:    "worker-a",
		Harness: "codex",
		Dir:     "/does/not/exist",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Launch missing remote dir = %v, want ErrInvalidInput", err)
	}
	if len(fm.placed) != 0 || len(fm.opened) != 0 {
		t.Fatalf("failed remote launch mutated local mux: placed=%v opened=%v", fm.placed, fm.opened)
	}

	// 4. Launch verifies remote directory and spawns directly inside the peer's
	// multiplexer over SSH (never mutating the local multiplexer), forwarding
	// exact remote Location while rejecting mismatched-host Locations.
	mismatchedDst := TargetLocation{Instance: "1", SessionID: "$1", Session: "Work A", WindowID: "@2", Window: "work"}
	if _, err := svc.Launch(context.Background(), LaunchOptions{
		Host:     "worker-a",
		Harness:  "codex",
		Dir:      "/home/agent/src/demo-api",
		Location: &mismatchedDst,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Launch(worker-a with local location) = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.Launch(context.Background(), LaunchOptions{
		Host:    "worker-a",
		Harness: "shell",
		Dir:     "/home/agent/src/demo-api",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Launch(worker-a shell) = %v, want ErrInvalidInput", err)
	}
	dst := TargetLocation{Instance: "worker-a::tmux:default", SessionID: "$4", Session: "Work A", WindowID: "@9", Window: "work"}
	res, err := svc.Launch(context.Background(), LaunchOptions{
		Host:     "worker-a",
		Harness:  "codex",
		Dir:      "/home/agent/src/demo-api",
		Model:    "gpt-5.4",
		Location: &dst,
	})
	if err != nil {
		t.Fatalf("Launch(worker-a): %v", err)
	}
	if res.Host != "worker-a" || res.ID != "rem-launched-1" || res.Dir != "/home/agent/src/demo-api" || res.PaneID != "remote:worker-a/rem-launched-1" {
		t.Fatalf("unexpected remote Launch result: res=%+v", res)
	}
	if len(fm.placed) != 0 || len(fm.opened) != 0 {
		t.Fatalf("remote Launch should not mutate local mux: placed=%v opened=%v", fm.placed, fm.opened)
	}
	if res.Location == nil || res.Location.Instance != "worker-a::tmux:default" {
		t.Fatalf("remote Launch Location = %+v, want worker-a:: prefix", res.Location)
	}
}

func TestSecurityBoundariesAndDoubleLaunchGuards(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now().UTC()

	// B4: Raw shell pane ID (%99) without AX Session tag must NOT be readable/writable via Turns/Send.
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Panes: []mux.Pane{{
				ID:       "%99",
				Cmd:      "zsh",
				Location: mux.Location{Instance: "1", SessionID: "$1", WindowID: "@1"},
			}},
			LiveSessions: map[string]mux.Pane{},
		},
		screens: map[string]string{"%99": "SECRET_ROOT_SHELL_OUTPUT"},
	}
	var permCalled int
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-live-1", Harness: "claude", Last: now}}}
		},
		SetPermissions: func(context.Context, config.Config, mux.Multiplexer, session.Session, string) error {
			permCalled++
			return nil
		},
	})
	if _, err := svc.Turns(context.Background(), "%99", 20, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Turns(%%99 plain shell) = %v, want ErrNotFound", err)
	}
	if err := svc.Send(context.Background(), SendOptions{ID: "%99", Text: "id", Enter: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Send(%%99 plain shell) = %v, want ErrNotFound", err)
	}

	// B5: ResolvePaneStream rejects missing WindowID and untrusted caller-supplied socket paths.
	if _, err := svc.ResolvePaneStream(context.Background(), mux.Location{SessionID: "$1"}, "%99"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ResolvePaneStream missing window_id = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.ResolvePaneStream(context.Background(), mux.Location{
		Instance:  "/tmp/untrusted-caller-socket", // portable-ok: simulated untrusted Unix socket argument
		SessionID: "$1",
		WindowID:  "@1",
	}, "%99"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ResolvePaneStream untrusted socket = %v, want ErrInvalidInput", err)
	}

	// B6: PlanSessionTerminal refuses browser-owned PTY fallback when no persistent mux is active.
	noMuxSvc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "none"
			return cfg, nil
		},
		Mux: mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-live-1", Harness: "claude", Last: now}}}
		},
	})
	if _, err := noMuxSvc.PlanSessionTerminal(context.Background(), "sess-live-1", TerminalOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("PlanSessionTerminal without persistent mux = %v, want ErrInvalidInput", err)
	}
	if _, err := noMuxSvc.BrowseHostDirs(context.Background(), "local", "~"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("BrowseHostDirs(local) with mux=none = %v, want ErrInvalidInput", err)
	}

	// B7: Resume(Yolo: true) on an already-live session calls SetPermissions instead of launching a duplicate.
	fm.inv.Panes = append(fm.inv.Panes, mux.Pane{
		ID:        "%5",
		Tag:       "sess-live-1",
		SessionID: "sess-live-1",
		Locator:   "main:1.0",
		Cmd:       "claude",
		Location:  mux.Location{Instance: "1", SessionID: "$1", WindowID: "@1"},
	})
	if err := svc.Resume(context.Background(), ResumeOptions{ID: "sess-live-1", Yolo: true}); err != nil {
		t.Fatalf("Resume(Yolo on live session): %v", err)
	}
	if permCalled != 1 || len(fm.opened) != 0 {
		t.Fatalf("Resume(Yolo) on live session: permCalled=%d opened=%v, want permCalled=1 opened=[]", permCalled, fm.opened)
	}
}

func TestRawTransportShellBoundaries(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX outer transport")
	}
	t.Setenv("POWERSHELL_TELEMETRY_OPTOUT", "1")
	t.Setenv("POWERSHELL_UPDATECHECK", "Off")
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "project")
	if err := os.MkdirAll(filepath.Join(dir, "subdir"), 0700); err != nil {
		t.Fatal(err)
	}
	ax := filepath.Join(home, "ax's test")
	if err := os.WriteFile(ax, []byte("#!/bin/sh\nprintf '%s\\n' \"$PWD\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Name: "fixture", Ax: ax, RawArgv: true, Transport: "env"}
	_, resolved, dirs, err := remoteListDirs(t.Context(), h, "~/project")
	if err != nil || resolved != dir || !slices.Equal(dirs, []string{filepath.Join(dir, "subdir")}) {
		t.Fatal(resolved, dirs, err)
	}
	extra := []string{"one two", "a'b", "$(echo bad); echo bad", "$HOME"}
	for _, sh := range []string{"posix", "pwsh"} {
		t.Run(sh, func(t *testing.T) {
			if sh == "pwsh" {
				if _, err := exec.LookPath("pwsh"); err != nil {
					t.Skip("pwsh unavailable")
				}
			}
			h.Shell = sh
			raw, err := remoteAXArgv(h, false, extra...)
			if err != nil || !slices.Equal(raw, append([]string{"env", ax}, extra...)) {
				t.Fatal(raw, err)
			}
			launchArgv, err := peerLaunchArgv(h, "codex", dir, "model test", "work", nil, true, extra)
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(launchArgv[0], launchArgv[1:]...).CombinedOutput()
			want := append([]string{"new", "--detach", "--dir=" + dir, "--json", "--model=model test", "--yolo", "--target=work", "--", "codex"}, extra...)
			lines := strings.Split(strings.TrimSpace(string(out)), "\n")
			if err != nil || len(lines) < 1 || !slices.Equal(lines[1:], want) {
				t.Fatalf("%s returned %q %v (want args %q)", sh, out, err, want)
			}
		})
	}
}
