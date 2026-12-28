//go:build darwin || linux

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

func TestManagedPickerClient(t *testing.T) {
	id := os.Getenv("AX_TEST_PICKER_SESSION")
	if id == "" {
		return
	}
	m := mux.NewForConfig(loadConfig())
	a := App{mux: m, find: finder.New(m, false)}
	switch os.Getenv("AX_TEST_PICKER_ACTION") {
	case "pick", "pick-rex-default", "pick-tmux", "pick-tern", "pick-tern-tsp", "pick-peer":
		a.Pick()
	case "attach":
		// A live mux with failing inventory must not redirect explicit attach.
		App{mux: &unavailableInventoryMux{}}.Attach([]string{id})
	case "current":
		a.Current([]string{"--json"})
	case "send":
		a.Send([]string{id, "probe"})
	case "archive":
		a.Archive([]string{id})
	default:
		t.Fatal("missing action")
	}
}

func TestManagedPickerDetachedLifecycle(t *testing.T) {
	home := isolate(t)
	// The PTY is a plain terminal, not the mux or popup running go test.
	for _, key := range []string{
		"TMUX", "TMUX_PANE", "AX_ORIGIN_TMUX_PANE", "ZELLIJ", "ZELLIJ_PANE_ID", "ZELLIJ_SESSION_ID", "ZELLIJ_SESSION_NAME",
		"TERM_PROGRAM", "REX_BLOCK", "REX_CLIENT", "AX_REX_CLIENT", "AX_REX_ORIGIN", "AX_REX_ORIGIN_SESSION", "AX_REX_ORIGIN_WINDOW",
		"TERN_PANE", "TERN_PANE_SOCKET", "AX_ORIGIN_TERN_PANE", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID",
		"HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "AX_DESKTOP_ORIGIN",
	} {
		t.Setenv(key, "")
	}
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	t.Setenv("TERM", "xterm-256color")
	id := uuid.NewString()
	t.Setenv("AX_TEST_PICKER_SESSION", id)
	t.Setenv("AX_SESSION_ID", id)
	t.Setenv("AX_TEST_PICKER_EXE", os.Args[0])
	const script = `printf 'PICKER_READY\n'
read -r line && test "$line" = probe || exit 1
AX_TEST_PICKER_ACTION=current "$AX_TEST_PICKER_EXE" -test.run='^TestManagedPickerClient$' > "$HOME/origin"
printf 'SENT_OK\n'
exec /bin/cat`
	start := func() broker.Info {
		t.Helper()
		info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: "fixture", Format: "fixture", Dir: home, Env: os.Environ(), Argv: []string{"/bin/sh", "-c", script}, Cols: 100, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = broker.Stop(context.Background(), info.ID, info.RunID) })
		return info
	}
	info := start()
	a := App{mux: mux.New("none")}
	v := a.listView("", retention.All, false)
	r := listReport(v)
	if len(r.Sessions) != 1 || r.Sessions[0].ID != id || !r.Sessions[0].Managed || r.Sessions[0].ManagedRunID != info.RunID || r.Sessions[0].State != state.Live || len(r.Sessions[0].LocationKeys) != 0 || len(filterActive(v.Sessions, nil)) != 1 {
		t.Fatalf("detached list: %+v", r.Sessions)
	}
	s := v.Sessions[0]
	if _, err := resolveCurrent(v, false); err == nil {
		t.Fatal("trusted AX_SESSION_ID without ancestry")
	}
	client := func(ctx context.Context, action string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagedPickerClient$")
		cmd.Env = append(os.Environ(), "AX_TEST_PICKER_ACTION="+action)
		return cmd
	}
	if out, err := client(t.Context(), "archive").CombinedOutput(); err == nil || !strings.Contains(string(out), "live") {
		t.Fatalf("archive of detached live Session: %v: %s", err, out)
	}
	if out, err := client(t.Context(), "send").CombinedOutput(); err != nil {
		t.Fatalf("send: %v: %s", err, out)
	}
	// Shell pickers join here. A claimed popup with no verifiable source
	// must not turn into a terminal attachment or acknowledge the visit.
	for _, action := range []string{"pick", "pick-rex-default", "pick-tmux", "pick-tern", "pick-tern-tsp", "pick-peer", "attach"} {
		t.Run(action, func(t *testing.T) {
			switch action {
			case "pick-rex-default":
				t.Setenv("REX_SERVER", "unix://"+filepath.Join(home, "missing.sock"))
				writeAppCfg(t, "offline=true\nauto_stores=false\nmux='rex'\n")
			case "pick-tmux":
				t.Setenv("TMUX", filepath.Join(home, "missing.sock")+",123,0")
				t.Setenv("AX_ORIGIN_TMUX_PANE", "#{pane_id}")
				writeAppCfg(t, "offline=true\nauto_stores=false\nmux='tmux'\n")
			case "pick-tern", "pick-tern-tsp":
				t.Setenv("TERM_PROGRAM", "tern")
				t.Setenv("TERN_PANE", "popup")
				if action == "pick-tern-tsp" {
					t.Setenv("TERN_PANE", "7")
					t.Setenv("AX_ORIGIN_TERN_PANE", "3")
				}
				t.Setenv("TERN_PANE_SOCKET", filepath.Join(home, "missing.sock"))
				t.Setenv("TERN_EXE", filepath.Join(home, "missing-tern"))
				writeAppCfg(t, "offline=true\nauto_stores=false\nmux='tern'\n")
			case "pick-peer":
				// Separate requester state. Only the transport can reach the owner.
				r.NodeID = "fixture-server"
				data, err := json.Marshal(r)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(home, "report"), data, 0600); err != nil {
					t.Fatal(err)
				}
				const transport = `#!/bin/sh
if [ "$1" != -t ]; then exec /bin/cat "$HOME/report"; fi
test "$#" = 6 && test "$2" = fixture && test "$3" = "'ax'" &&
test "$4" = "'__ax_view'" && test "$5" = "'$AX_TEST_PICKER_SESSION'" &&
test "$6" = "'$AX_TEST_PICKER_RUN'" || exit 42
export XDG_STATE_HOME="$HOME/state"
exec "$AX_TEST_PICKER_EXE" __ax_view "$AX_TEST_PICKER_SESSION" "$AX_TEST_PICKER_RUN"`
				if err := os.WriteFile(filepath.Join(home, "ssh"), []byte(transport), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("AX_TEST_PICKER_RUN", info.RunID)
				writeAppCfg(t, fmt.Sprintf("offline=true\nauto_stores=false\nmux='none'\n[[host]]\nname='peer'\ntransport='%s/ssh fixture'\nshell='posix'\n", home))
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			cmd := client(ctx, action)
			var requester string
			if action == "pick-peer" {
				requester = t.TempDir()
				cmd.Env = append(cmd.Env, "XDG_STATE_HOME="+requester)
			}
			tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 35, Cols: 140})
			if err != nil {
				t.Fatal(err)
			}
			defer tty.Close()
			defer func() {
				if cmd.ProcessState == nil {
					cmd.Process.Kill()
					cmd.Wait()
				}
			}()
			var screen strings.Builder
			readUntil := func(marker string) string {
				t.Helper()
				buf := make([]byte, 8192)
				for !strings.Contains(view.StripANSI(screen.String()), marker) {
					n, err := tty.Read(buf)
					screen.Write(buf[:n])
					if err != nil {
						t.Fatalf("waiting for %s: %v: %s", marker, err, screen.String())
					}
				}
				return view.StripANSI(screen.String())
			}
			if action != "attach" {
				frame := readUntil("fixture")
				if !strings.Contains(frame, "help") {
					frame = readUntil("help")
				}
				keys := "\r"
				if action == "pick-tern" || action == "pick-peer" {
					keys = "E"
				}
				if strings.Contains(frame, "enter collapse group") {
					keys = "j" + keys
				}
				if _, err := tty.WriteString(keys); err != nil {
					t.Fatal(err)
				}
			}
			if action == "pick-tmux" || action == "pick-tern-tsp" {
				readUntil("cannot verify")
				if current, ok := broker.Lookup(id); !ok || current.RunID != info.RunID || len(current.Clients) != 0 {
					t.Fatalf("unverified popup attached or changed the run: %+v", current)
				}
				if _, err := tty.WriteString("q"); err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(&screen, tty)
				if err := cmd.Wait(); err != nil {
					t.Fatalf("cancel rejected picker: %v: %s", err, screen.String())
				}
				return
			}
			readUntil("SENT_OK")
			current, ok := broker.Lookup(id)
			if !ok || current.PID != info.PID || current.RunID != info.RunID || len(current.Clients) != 1 ||
				action != "pick-peer" && current.Clients[0] != cmd.Process.Pid {
				t.Fatalf("wrong owner or viewer: %+v", current)
			}
			r := broker.LookupClients(t.Context(), info.Harness, id, info.RunID)
			if r == nil || r.LastVisit == nil || r.LastVisit.PID != current.Clients[0] || r.LastVisit.RunID != info.RunID {
				t.Fatalf("missing plain terminal visit: %+v", r)
			}
			if _, err := tty.WriteString(action + "-terminal-input\r"); err != nil {
				t.Fatal(err)
			}
			readUntil(action + "-terminal-input")
			if _, err := tty.Write([]byte{0x1d}); err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(&screen, tty)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("detach: %v: %s", err, screen.String())
			}
			if now, ok := broker.Lookup(id); !ok || now.PID != info.PID || now.RunID != info.RunID {
				t.Fatalf("viewer exit replaced owner: %+v", now)
			}
			if action == "pick-peer" {
				t.Setenv("XDG_STATE_HOME", requester)
				if meta.OpenedAt("peer/"+id).IsZero() || !meta.OpenedAt(id).IsZero() {
					t.Fatal("the requesting terminal did not select the host-qualified Session")
				}
			}
		})
	}
	peer := s
	peer.Host, peer.ManagedRun = "peer", nil
	rows := []session.Session{s, peer}
	before := meta.OpenedAt(id)
	out := captureStdout(t, func() {
		mx := &countedPaneMux{}
		n, err := (App{mux: mx}).openWindows(v.Config, rows, rows, nil)
		if err != nil || n != 0 || mx.reads != 0 || len(mx.opens)+len(mx.focuses) != 0 {
			t.Fatalf("background managed selection reached mux: %+v, %v", mx, err)
		}
		if err := a.act(nomuxChoice(rows...)); err != nil {
			t.Fatal(err)
		}
	})
	if out != "" || !before.Equal(meta.OpenedAt(id)) || !meta.OpenedAt(session.Key(peer)).IsZero() {
		t.Fatalf("batch emitted a command or acknowledged a visit: %q", out)
	}
	data, err := os.ReadFile(filepath.Join(home, "origin"))
	var origin currentReport
	if err != nil || json.NewDecoder(strings.NewReader(string(data))).Decode(&origin) != nil || origin.ID != id || !origin.Live || origin.Source != "origin" {
		t.Fatalf("current from supervised child: %v: %s", err, data)
	}
	cfg := v.Config
	cfg.Harnesses = []config.Harness{{Name: "fixture", Format: "fixture", ResumeArgv: []string{"/bin/sh"}, SkipPermissions: "--unsafe"}}
	if err := SetSessionPermissions(t.Context(), cfg, a.mux, s, "on"); err == nil || !strings.Contains(err.Error(), "saved") {
		t.Fatalf("unsaved restart: %v", err)
	}
	if err := service.New(service.Options{Mux: a.mux}).KillLocal(t.Context(), cfg, v.Sessions, id); err != nil {
		t.Fatal(err)
	}
	if _, ok := broker.Lookup(id); ok {
		t.Fatal("kill left managed owner running")
	}
	replacement := start()
	batch := service.OpenBatch{Config: cfg, Mux: a.mux, Sessions: v.Sessions, Focus: true}
	if _, err := batch.Visit(t.Context(), s); !errors.Is(err, errManagedChanged) {
		t.Fatalf("stale visit: %v", err)
	}
	if err := SetSessionPermissions(t.Context(), cfg, a.mux, s, "on"); !errors.Is(err, errManagedChanged) {
		t.Fatalf("stale permissions: %v", err)
	}
	if err := a.killSessions(nil, v.Sessions); !errors.Is(err, errManagedChanged) {
		t.Fatalf("stale picker kill: %v", err)
	}
	if now, ok := broker.Lookup(id); !ok || now.RunID != replacement.RunID {
		t.Fatalf("replacement affected by stale action: %+v", now)
	}
}

func TestManagedPickerAppliesShellOnce(t *testing.T) {
	home := isolate(t)
	wrapper := filepath.Join(home, "wrapper")
	fixture := filepath.Join(home, "fixture")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\necho called >> \"$HOME/invocations\"\nexec /bin/sh \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture, []byte("#!/bin/sh\necho READY\nread -r line\n"), 0700); err != nil {
		t.Fatal(err)
	}
	writeAppCfg(t, fmt.Sprintf("offline=true\nauto_stores=false\nshell=%q\n[[harness]]\nname='fixture'\nlaunch_argv=[%q]\n", nativeShellCommand([]string{wrapper, "-c"}), fixture))
	m := &recordingWindowMux{}
	a := App{mux: m, find: scriptedFinder{dir: home}, dirs: staticDirs{home}}
	if err := a.newLocalSession("fixture", false, nil, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	if len(m.opens) != 1 || m.opens[0].sessionID == "" {
		t.Fatalf("expected one managed placement: %+v", m.opens)
	}
	open := m.opens[0]
	info := runManagedViewer(t, open.cmd, open.dir, open.sessionID)
	defer broker.Stop(t.Context(), info.ID, info.RunID)
	if data, err := os.ReadFile(filepath.Join(home, "invocations")); err != nil || string(data) != "called\n" {
		t.Fatalf("shell invocations: %q, %v", data, err)
	}
}

func waitPermissionPTY(t *testing.T, info broker.Info) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		st, err := broker.Readiness(t.Context(), info.ID, info.RunID)
		if err == nil && st.PTYReady() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("permission fixture not ready: %+v %v", st, err)
		}
	}
}

func managedPermissionSession(t *testing.T) (config.Config, broker.Info) {
	t.Helper()
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	h := harnessByName(cfg.Harnesses)["claude"]
	h.ResumeArgv, h.LaunchArgv, h.SkipPermissions = []string{"/bin/cat"}, []string{"/bin/cat"}, "-u"
	cfg.Harnesses = []config.Harness{h}
	id := uuid.NewString()
	writeClaudeTranscript(t, home, id, "idle")
	path := filepath.Join(home, ".claude", "projects", "proj", id+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "{\"type\":\"assistant\",\"cwd\":%q,\"message\":{\"id\":\"b\",\"content\":\"done\"},\"timestamp\":\"2026-07-02T00:00:02Z\"}\n", home)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	args := []string{"/bin/sh", "-c", `stty raw -echo; printf '\033[?2004h'; exec /bin/cat`}
	info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: h.Name, Format: h.Format, Dir: home, Env: os.Environ(), Argv: args})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if now, ok := broker.Lookup(id); ok {
			_ = broker.Stop(context.Background(), id, now.RunID)
		}
	})
	waitPermissionPTY(t, info)
	return cfg, info
}

func TestManagedPermissionDraftPreservesOwner(t *testing.T) {
	cfg, info := managedPermissionSession(t)
	row := session.Index(cfg)[0]
	if err := state.WriteHook(info.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	viewer, err := broker.Open(t.Context(), info.ID, info.RunID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	if _, err := viewer.Write([]byte("unsent")); err != nil {
		t.Fatal(err)
	}
	err = SetSessionPermissions(t.Context(), cfg, mux.New("none"), row, "on")
	if err == nil || !strings.Contains(err.Error(), "draft") {
		t.Fatalf("expected draft refusal, got %v", err)
	}
	st, err := broker.Readiness(t.Context(), info.ID, info.RunID)
	if err != nil || st.Info.PID != info.PID || !st.UnsubmittedDraft {
		t.Fatalf("lost run or draft: %+v, %v", st, err)
	}
}

func TestManagedPickerPermissionRestart(t *testing.T) {
	cfg, info := managedPermissionSession(t)
	id := info.ID
	rows := session.Index(cfg)
	if len(rows) != 1 || rows[0].File == "" || !rows[0].Managed || rows[0].Dir == "" {
		t.Fatalf("missing saved owner: %+v", rows)
	}
	m := &unavailableInventoryMux{}
	for _, signal := range []string{"working", "input"} {
		if err := state.WriteHook(id, signal); err != nil {
			t.Fatal(err)
		}
		if err := SetSessionPermissions(t.Context(), cfg, m, rows[0], "on"); err == nil || !strings.Contains(err.Error(), "working or waiting") {
			t.Fatalf("restart while %s: %v", signal, err)
		}
		if now, ok := broker.Lookup(id); !ok || now.RunID != info.RunID {
			t.Fatalf("interrupted %s run: %+v", signal, now)
		}
	}
	if err := state.WriteHook(id, "stop"); err != nil {
		t.Fatal(err)
	}
	if err := SetSessionPermissions(t.Context(), cfg, m, rows[0], "on"); err != nil {
		t.Fatal(err)
	}
	next, ok := broker.Lookup(id)
	if !ok || next.RunID == info.RunID || next.PID == info.PID || len(next.Clients) > 0 || len(m.opens) > 0 {
		t.Fatalf("did not resume headless: %+v", next)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !slices.Equal(live.ProcessArgv(next.PID), []string{"/bin/cat", "-u"}) {
		if time.Now().After(deadline) {
			t.Fatalf("replacement argv: %q", live.ProcessArgv(next.PID))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestManagedPermissionPreflightKeepsOriginalRun(t *testing.T) {
	cfg, info := managedPermissionSession(t)
	row := session.Index(cfg)[0]
	if err := state.WriteHook(info.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	reject := func(cfg config.Config, selected session.Session, want error) {
		t.Helper()
		err := SetSessionPermissions(t.Context(), cfg, mux.New("none"), selected, "on")
		if err == nil || want != nil && !errors.Is(err, want) {
			t.Fatalf("unexpected permission result: %v, want refusal %v", err, want)
		}
		if now, ok := broker.Lookup(info.ID); !ok || now.RunID != info.RunID || now.PID != info.PID {
			t.Fatalf("preflight stopped the selected run: %+v (%v)", now, err)
		}
	}
	h := cfg.Harnesses[0]
	bad := cfg
	bad.Harnesses = []config.Harness{h}
	bad.Harnesses[0].ResumeArgv = []string{filepath.Join(row.Dir, "missing", "cat")}
	reject(bad, row, os.ErrNotExist)
	bad.Harnesses[0].ResumeArgv = []string{"/bin/cat", "--help"}
	reject(bad, row, nil)
	alias := h
	alias.Name = "second"
	bad.Harnesses = []config.Harness{h, alias}
	reject(bad, row, service.ErrAmbiguousID)

	// The original file remains first, even on a fresh scan. Rechecking
	// only its path and the supervisor pin cannot detect this collision.
	other := t.TempDir()
	writeClaudeTranscript(t, other, info.ID, "different conversation")
	h.Stores = append(slices.Clone(h.EffectiveStores()), config.Store{Glob: filepath.Join(other, ".claude", "projects", "*", "*.jsonl")})
	cfg.Harnesses[0] = h
	fresh := session.Index(cfg)
	if len(fresh) != 1 || fresh[0].File != row.File || !fresh[0].AmbiguousHistory {
		t.Fatalf("expected one deduplicated managed row: %+v", fresh)
	}
	reject(cfg, row, service.ErrAmbiguousID)
	reject(cfg, fresh[0], service.ErrAmbiguousID)
	if err := os.Remove(row.File); err != nil {
		t.Fatal(err)
	}
	reject(cfg, row, nil)
}

func TestManagedNodePermissionRestart(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("requires Node for npm bin fixture")
	}
	for _, name := range []string{"claude", "codex", "opencode"} {
		t.Run(name, func(t *testing.T) {
			home := adoptionHome(t)
			t.Setenv("PATH", home+":"+filepath.Dir(node)+":/usr/bin:/bin")
			id := uuid.NewString()
			if name == "opencode" {
				id = "ses_external"
			}
			externalHistory(t, home, home, name, id)
			cfg, err := config.Load()
			if err != nil {
				t.Fatal(err)
			}
			h := harnessByName(cfg.Harnesses)[name]
			cfg.Harnesses = []config.Harness{h}
			const fixture = `#!/usr/bin/env node
process.stdin.setRawMode(true)
process.stdin.resume()
process.stdout.write("\x1b[?2004hREADY")
`
			script := filepath.Join(home, "npm package", "cli.js")
			adoptionFile(t, script, fixture, 0700)
			bin := filepath.Join(home, name)
			if err := os.Symlink(script, bin); err != nil {
				t.Fatal(err)
			}
			extra := []string{"--model", "a model", "--verbose"}
			args := append([]string{bin, h.SkipPermissions}, extra...)
			info, err := broker.Start(t.Context(), broker.Spec{ID: id, Harness: name, Format: h.Format, Dir: home, Env: os.Environ(), Argv: args})
			if err != nil {
				t.Fatal(err)
			}
			waitNode := func(pid int) []string {
				t.Helper()
				for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
					argv := live.ProcessArgv(pid)
					if len(argv) > 1 && filepath.Base(argv[0]) == "node" && argv[1] == bin {
						return argv
					}
					if time.Now().After(deadline) {
						t.Fatalf("missing npm script argv: %q", argv)
					}
				}
			}
			waitNode(info.PID)
			waitPermissionPTY(t, info)
			rows := session.Index(cfg)
			if len(rows) != 1 || !rows[0].Managed || !state.ComputeWithConfig(cfg, rows, nil, nil)[id].Yolo {
				t.Fatalf("managed Node permission flag missing: %+v", rows)
			}
			other := filepath.Join(home, "other", name)
			adoptionFile(t, other, fixture, 0700)
			wrong := h
			wrong.ResumeArgv, wrong.LaunchArgv = slices.Clone(h.ResumeArgv), slices.Clone(h.LaunchArgv)
			wrong.ResumeArgv[0], wrong.LaunchArgv[0] = other, other
			cfg.Harnesses[0] = wrong
			if state.ComputeWithConfig(cfg, rows, nil, nil)[id].Yolo {
				t.Fatal("trusted unrelated script with the same basename")
			}
			if err := SetSessionPermissions(t.Context(), cfg, mux.New("none"), rows[0], "off"); err == nil {
				t.Fatal("accepted unrelated script")
			}
			if cur, ok := broker.Lookup(id); !ok || cur.RunID != info.RunID || cur.PID != info.PID {
				t.Fatalf("unrelated script was stopped: %+v", cur)
			}
			cfg.Harnesses[0] = h
			if err := state.WriteHook(id, "stop"); err != nil {
				t.Fatal(err)
			}
			if err := SetSessionPermissions(t.Context(), cfg, mux.New("none"), rows[0], "off"); err != nil {
				t.Fatal(err)
			}
			next, ok := broker.Lookup(id)
			if !ok || next.RunID == info.RunID {
				t.Fatalf("no replacement: %+v", next)
			}
			got := waitNode(next.PID)
			want := append(extra, strings.Fields(h.GuardedPermissions)...)
			if len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) || slices.Contains(got, h.SkipPermissions) {
				t.Fatalf("wrong guarded flags: %q", got)
			}
			if state.ComputeWithConfig(cfg, session.Index(cfg), nil, nil)[id].Yolo {
				t.Fatal("guarded replacement still shows YOLO")
			}
		})
	}
}

func TestManagedPermissionRestartLeavesClientsDisconnected(t *testing.T) {
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables isolated tmux")
	}
	cfg, info := managedPermissionSession(t)
	socket := "ax-viewers-" + uuid.NewString()
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	defer func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() }()
	origin := run("-f", "/dev/null", "new-session", "-d", "-s", "test", "-P", "-F", "#{pane_id}", "/bin/cat")
	t.Setenv("TMUX", run("display-message", "-p", "#{socket_path},#{pid},0"))
	t.Setenv("TMUX_PANE", origin)
	run("set-option", "-gw", "remain-on-exit", "on")
	for range 2 {
		run("new-window", "-d", self(), "__ax_view", info.ID, info.RunID)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if now, ok := broker.Lookup(info.ID); ok && len(now.Clients) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("both tmux terminals must be attached before restart")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := state.WriteHook(info.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	rows := session.Index(cfg)
	if len(rows) != 1 || rows[0].ID != info.ID {
		t.Fatalf("wrong fixture: %+v", rows)
	}
	if err := SetSessionPermissions(t.Context(), cfg, mux.New("tmux"), rows[0], "on"); err != nil {
		t.Fatal(err)
	}
	next, ok := broker.Lookup(info.ID)
	if !ok || next.RunID == info.RunID || len(next.Clients) != 0 {
		t.Fatalf("expected a detached replacement run: %+v", next)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		// The native mux, not AX, decides what to do with the old terminals.
		panes := run("list-panes", "-a", "-F", "#{pane_id}:#{pane_dead}")
		if strings.Count(panes, ":1") == 2 && strings.Contains(panes, origin+":0") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("old terminals were not left to exit: %s", panes)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestManagedPickerWireTargetsAndPeer(t *testing.T) {
	home := isolate(t)
	s := session.Session{Details: session.Details{ID: uuid.NewString(), Harness: "fixture"}, Managed: true, ManagedRun: &broker.Info{RunID: uuid.NewString()}}
	inv := &mux.Inventory{Scope: "tmux:test", Windows: map[string]mux.LocationRecord{}, LiveSessions: map[string]mux.Pane{}}
	var want []string
	for i := 1; i <= 3; i++ {
		loc := mux.Location{Instance: "instance", SessionID: "$1", WindowID: fmt.Sprintf("@%d", i)}
		p := mux.Pane{Agent: s.Harness, ID: fmt.Sprintf("%%%d", i), PID: 100 + i, Location: loc, Locator: "viewer", SessionID: s.ID, Managed: true, SessionVerified: i != 3}
		inv.Panes = append(inv.Panes, p)
		inv.Windows[loc.Key()] = mux.LocationRecord{Location: loc, Agents: []string{s.ID}}
		if p.SessionVerified {
			inv.LiveSessions[s.ID] = p
			want = append(want, loc.Key())
		}
	}
	rep := listReport(finder.View{Sessions: []session.Session{s}, Inventory: inv, Meta: map[string]view.RowMeta{s.ID: {Runtime: state.Runtime{State: state.Live}}}})
	if !slices.Equal(rep.Sessions[0].LocationKeys, want) {
		t.Fatalf("wrong Target keys: %+v", rep.Sessions)
	}
	for i, loc := range rep.Locations {
		if slices.Contains(loc.Agents, s.ID) != (i < 2) {
			t.Fatalf("wrong Target membership: %+v", rep.Locations)
		}
	}
	peer := fromWire(rep.Sessions[0], "managed-peer")
	rep.NodeID = "selected-node"
	host := config.Host{Name: peer.Host, Transport: "sh " + filepath.Join(home, "peer"), Shell: "posix"}
	writeAppCfg(t, fmt.Sprintf("offline=true\nauto_stores=false\n[[host]]\nname=%q\ntransport=%q\nshell='posix'\n", host.Name, host.Transport))
	if err := os.WriteFile(filepath.Join(home, "peer"), []byte("#!/bin/sh\ncat \"$HOME/report\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	publish := func() {
		t.Helper()
		data, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "report"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	choice := nomuxChoice(peer)
	choice.Config = loadConfig()
	choice.WithArgs = true
	choice.ResumeLocations = map[string]mux.Location{session.Key(peer): {SessionID: "old", WindowID: "old"}}
	mx := &countedPaneMux{}
	mx.panes = []mux.Pane{{ID: "%1", SessionID: session.Key(peer), Endpoint: "old"}}
	a := App{mux: mx, fed: newFederation(choice.Config.Hosts)}
	a.fed.refresh(time.Now(), nil).Wait()
	local, remote := captureExec(t)
	reject := func(reason string) {
		t.Helper()
		publish()
		err := a.act(choice)
		if _, ok := err.(finder.SelectionError); !ok || len(*local)+len(*remote)+mx.reads+len(mx.opens)+len(mx.focuses) != 0 || !meta.OpenedAt(session.Key(peer)).IsZero() {
			t.Fatalf("%s reached a terminal or dismissed the picker: %+v %v %v", reason, mx, *remote, err)
		}
	}
	original := rep.Sessions[0]
	rep.Sessions[0].ManagedRunID = uuid.NewString()
	reject("replacement run")
	rep.Sessions[0] = original
	rep.Sessions[0].State = ""
	reject("stopped")
	rep.Sessions[0] = original
	rep.Sessions = append(rep.Sessions, original)
	reject("ambiguous report")
	rep.Sessions = rep.Sessions[:1]
	rep.NodeID = "replacement-node"
	reject("replacement node")
	rep.NodeID = "selected-node"
	choice.Picked[0].ManagedRunID = ""
	reject("missing pin")
	choice.Picked[0] = peer
	selected := choice.Config.Hosts[0]
	choice.Config.Hosts[0].Transport = "ssh replaced"
	reject("changed endpoint")
	choice.Config.Hosts[0] = selected
	if err := a.act(choice); err != nil || len(*local) != 0 || len(*remote) != 1 || !strings.Contains((*remote)[0], "__ax_view") ||
		!strings.Contains((*remote)[0], peer.ManagedRunID) || !strings.Contains((*remote)[0], peer.ID) || strings.Contains((*remote)[0], "attach") ||
		mx.reads+len(mx.opens)+len(mx.focuses) != 0 || meta.OpenedAt(session.Key(peer)).IsZero() || !meta.OpenedAt(peer.ID).IsZero() {
		t.Fatalf("unverified peer handoff: %+v %v %v", mx, *remote, err)
	}
	rep.NodeID = "replacement-node"
	publish()
	a.fed.refresh(time.Now().Add(time.Minute), nil).Wait()
	if err := a.act(choice); err == nil || len(*remote) != 1 {
		t.Fatal("a background refresh redirected the selected node")
	}
}
