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

	origExec := remoteHostExec
	t.Cleanup(func() { remoteHostExec = origExec })

	remoteHostExec = func(_ context.Context, argv []string) ([]byte, error) {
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
					{Details: session.Details{ID: "r1", Harness: "codex", Dir: "/home/worker/src/lab-api"}},
				},
			}
			return json.Marshal(rep)
		}
		if strings.Contains(joined, "/does/not/exist") {
			return []byte("HOME:/home/worker\nEXISTS:0\nPREFIX:/does/not\n"), nil
		}
		return []byte("HOME:/home/worker\nEXISTS:1\nPREFIX:/home/worker/src/lab-api\nDIR:/home/worker/src/lab-api/cmd\nDIR:/home/worker/src/lab-api/internal\n"), nil
	}

	cfg := config.Default()
	cfg.Hosts = []config.Host{
		{Name: "cx-001", Transport: "ssh -t cx-001", Shell: "posix", Ax: "/home/worker/.local/bin/ax"},
		{Name: "offline-box", Transport: "ssh offline-box", Shell: "posix"},
	}
	fm := &fakeMux{active: true}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	// 1. CheckHost verifies remote connectivity, harnesses, home, and recent dirs.
	chk, err := svc.CheckHost(context.Background(), "cx-001")
	if err != nil {
		t.Fatalf("CheckHost(cx-001): %v", err)
	}
	if !chk.Online || chk.OS != "linux" || chk.Home != "/home/worker" || len(chk.RecentDirs) != 1 || chk.RecentDirs[0] != "/home/worker/src/lab-api" {
		t.Fatalf("unexpected CheckHost result: %+v", chk)
	}
	if dirs := chk.RecentDirsByHarness["codex"]; len(dirs) != 1 || dirs[0] != "/home/worker/src/lab-api" {
		t.Fatalf("CheckHost RecentDirsByHarness[codex] = %v, want [/home/worker/src/lab-api]", dirs)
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
	dirsRes, err := svc.BrowseHostDirs(context.Background(), "cx-001", "/home/worker/src/lab-api")
	if err != nil {
		t.Fatalf("BrowseHostDirs(cx-001): %v", err)
	}
	if !dirsRes.Online || !dirsRes.Exists || len(dirsRes.Dirs) != 2 || dirsRes.Dirs[0] != "/home/worker/src/lab-api/cmd" {
		t.Fatalf("unexpected BrowseHostDirs result: %+v", dirsRes)
	}

	// 3. Launch rejects a missing remote directory BEFORE modifying local mux.
	if _, err := svc.Launch(context.Background(), LaunchOptions{
		Host:    "cx-001",
		Harness: "codex",
		Dir:     "/does/not/exist",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Launch missing remote dir = %v, want ErrInvalidInput", err)
	}
	if len(fm.placed) != 0 || len(fm.opened) != 0 {
		t.Fatalf("failed remote launch mutated local mux: placed=%v opened=%v", fm.placed, fm.opened)
	}

	// 4. Launch verifies remote directory and places interactive SSH command in local Target.
	dst := TargetLocation{Instance: "1", SessionID: "$1", Session: "Lab cx-001", WindowID: "@2", Window: "work"}
	res, err := svc.Launch(context.Background(), LaunchOptions{
		Host:     "cx-001",
		Harness:  "codex",
		Dir:      "/home/worker/src/lab-api",
		Model:    "gpt-5.4",
		Location: &dst,
	})
	if err != nil {
		t.Fatalf("Launch(cx-001): %v", err)
	}
	if res.Host != "cx-001" || res.Dir != "/home/worker/src/lab-api" || len(fm.placed) != 1 || fm.placed[0].WindowID != "@2" {
		t.Fatalf("unexpected remote Launch result: res=%+v placed=%+v", res, fm.placed)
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
		Instance:  "/tmp/untrusted-caller-socket",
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
			command, err := buildRemoteLaunchCommand(h, "codex", dir, "model test", true, extra)
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("sh", "-c", command).CombinedOutput()
			want := append([]string{dir, "codex", "--model", "model test", "--dangerously-bypass-approvals-and-sandbox"}, extra...)
			if err != nil || !slices.Equal(strings.Split(strings.TrimSpace(string(out)), "\n"), want) {
				t.Fatalf("%s returned %q %v", sh, out, err)
			}
		})
	}
}
