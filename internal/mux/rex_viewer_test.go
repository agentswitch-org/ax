//go:build darwin || linux

package mux

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/creack/pty"
)

func TestRexViewerOriginLinkedWindows(t *testing.T) {
	old := ternViewerClientsFn
	t.Cleanup(func() { ternViewerClientsFn = old })
	ternViewerClientsFn = func([]string) map[int]ternViewerClient {
		return map[int]ternViewerClient{
			91: {source: "$1", instance: "100:200", windowID: "@2", paneID: "%3"},
			92: {source: "$1", instance: "100:200", windowID: "@2", paneID: "%gone"},
			93: {source: "$1", instance: "100:200", windowID: "@2", paneID: "%3"},
		}
	}
	first := Location{Instance: "tmux::100:200", SessionID: "$1", WindowID: "@2"}
	linked := first
	linked.SessionID = "$2"
	viewer := Location{Instance: "rex::rex:server", SessionID: "session:a", WindowID: "window:viewer"}
	mixed := viewer
	mixed.WindowID = "window:mixed"
	for _, origin := range []string{"rex::block:1", "rex::block:2"} {
		inv := Inventory{Scope: "composite:rex+tmux", Origin: viewer, OriginPane: origin,
			memberScopes: map[string]string{"rex": "rex:test", "tmux": "tmux:" + filepath.Join(t.TempDir(), "s")},
			Windows:      map[string]LocationRecord{},
			Panes: []Pane{
				{ID: "tmux::%3", Location: first}, {ID: "tmux::%3", Location: linked},
				{ID: "rex::block:1", Location: viewer, PID: 91, Cmd: "tmux"},
				{ID: "rex::block:2", Location: viewer, PID: 92, Cmd: "tmux"},
				{ID: "rex::block:3", Location: mixed, PID: 93, Cmd: "tmux"},
				{ID: "rex::block:4", Location: mixed, PID: 94, Cmd: "zsh"},
			}}
		for _, loc := range []Location{first, linked, viewer, mixed} {
			inv.Windows[loc.Key()] = LocationRecord{Location: loc}
		}
		deduplicateTernTmuxViewers(&inv)
		if len(inv.viewerPanes) != 2 || len(inv.Panes) != 4 || inv.Windows[viewer.Key()].IsTarget() || !inv.Windows[mixed.Key()].IsTarget() {
			t.Fatalf("viewer visibility: %+v", inv)
		}
		if origin == "rex::block:1" && (inv.Origin != first || inv.OriginPane != "tmux::%3") || origin == "rex::block:2" && (inv.Origin.IsTarget() || inv.OriginPane != "") {
			t.Fatalf("misdirected %s to %+v %s", origin, inv.Origin, inv.OriginPane)
		}
	}
}

func TestRexViewerSSHOwnership(t *testing.T) {
	pid := os.Getpid()
	a := sshAttach{fields: []string{"ssh", "-t", "box"}, id: "chat"}
	v := sshViewer{Block: "block:viewer", PID: pid, Started: live.ProcessStartedAt(pid)}
	loc := Location{Instance: "rex:test", SessionID: "session:a", WindowID: "window:1"}
	p := Pane{Location: loc, ID: v.Block, Cmd: "ssh", PID: pid}
	old := processArgvFn
	t.Cleanup(func() { processArgvFn = old })
	argv := []string{"ssh", "-t", "box", "ax", "attach", "chat"}
	processArgvFn = func(int) []string { return argv }
	check := func(wantID string, wantErr bool) {
		t.Helper()
		got, err := v.rexBlock(Inventory{Origin: loc, Panes: []Pane{p}, Complete: true}, a)
		if got.ID != wantID || (err != nil) != wantErr {
			t.Fatalf("viewer = %q, %v; want %q, error=%v", got.ID, err, wantID, wantErr)
		}
	}
	check(v.Block, false)
	p.Location.SessionID = "session:other"
	check("", true)
	p.Location = loc
	p.PID = 0
	check("", true)
	p.PID = pid + 1
	check("", false)
	p.PID = pid
	v.Started = v.Started.Add(-time.Second)
	check("", false)
	v.Started = live.ProcessStartedAt(pid)
	argv[5] = "chat-extra"
	check("", true)
	argv = nil
	check("", true)
}

func privateRexViewer(t *testing.T) (string, rexCreatedSession, rexMux) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exe, err := rexcli.LookPath()
	must(err)
	clearMuxHost(t)
	root, err := os.MkdirTemp("/tmp", "ax-rex-viewer-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	for _, key := range []string{"REX_BLOCK", "REX_CLIENT", "AX_REX_CLIENT", "AX_REX_ORIGIN", "AX_REX_ORIGIN_SESSION", "AX_REX_ORIGIN_WINDOW", "AX_SESSION_ID", "TMUX_PANE", "AX_ORIGIN_TMUX_PANE"} {
		t.Setenv(key, "")
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("PATH", filepath.Dir(exe)+":"+os.Getenv("PATH"))
	endpoint := "unix://" + filepath.Join(root, "rex.sock")
	t.Setenv("REX_SERVER", endpoint)
	init := filepath.Join(root, "init.lua")
	must(os.WriteFile(init, nil, 0600))
	server := exec.Command(exe, "--autostart=false", "server", "run", "--listen", endpoint, "--state-dir", root, "--restore=false", "--config", init)
	must(server.Start())
	t.Cleanup(func() { _ = server.Process.Signal(syscall.SIGTERM); _ = server.Wait() })
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, ok := probedRex(); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("isolated Rex did not start")
		}
		time.Sleep(25 * time.Millisecond)
	}
	out, err := exec.Command(exe, "--server", endpoint, "--autostart=false", "new", "source", "--json", "--shell=none", "--", "/bin/cat").Output()
	must(err)
	var source rexCreatedSession
	must(json.Unmarshal(out, &source))
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", source.Initial[0].Blocks[0])
	return root, source, currentRex()
}

func TestRexTmuxExecutable(t *testing.T) {
	clearMuxHost(t)
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("MISE_DATA_DIR", "")
	t.Setenv("PATH", ".")
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:01234567-89ab-cdef-0123-456789abcde1")
	t.Setenv("AX_REX_ORIGIN", "block:01234567-89ab-cdef-0123-456789abcde2")
	install := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		if got, err := tmuxExecutable(); got != want || (err == nil) != (want != "") {
			t.Fatalf("tmux = %q, %v; want %q", got, err, want)
		}
	}
	install(filepath.Join(root, "tmux"))
	check("") // relative PATH
	mise := filepath.Join(root, ".local", "share", "mise")
	install(filepath.Join(mise, "shims", "tmux"))
	t.Setenv("PATH", filepath.Join(mise, "shims"))
	versions := filepath.Join(mise, "installs", "tmux")
	install(filepath.Join(versions, "latest", "tmux"))
	check("") // no project shim or alias
	bin := filepath.Join(versions, "3.8", "tmux")
	install(bin)
	check(bin)
	t.Setenv("PATH", "")
	check(bin)
	t.Setenv("TERM_PROGRAM", "")
	check("") // no new bootstrap path outside Rex
	t.Setenv("TERM_PROGRAM", "rex")
	install(filepath.Join(versions, "3.7", "bin", "tmux"))
	check("") // ambiguous
	t.Setenv("PATH", root)
	check(filepath.Join(root, "tmux"))
}

// Exercise Enter in the actual no-login picker. The private server has no
// app, so a confirmed link must survive the subsequent app-switch refusal.
func TestRexPopupTmuxViewer(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_REX_VIEWERS=1 and AX_TEST_BINARY")
	}
	t.Run("missing", func(t *testing.T) { testRexPopupTmux(t, ax, false) })
	t.Run("installed", func(t *testing.T) { testRexPopupTmux(t, ax, true) })
}

func testRexPopupTmux(t *testing.T, ax string, installed bool) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	binary, err := exec.LookPath("tmux")
	must(err)
	rex, err := rexcli.LookPath()
	must(err)
	t.Setenv("PATH", filepath.Dir(rex)+":/usr/bin:/bin")
	t.Setenv("MISE_DATA_DIR", "")
	t.Setenv("XDG_DATA_HOME", "")
	root, source, r := privateRexViewer(t)
	// Even /usr/bin can include tmux. Give the picker just its native tools.
	tools := filepath.Join(root, "tools")
	must(os.Mkdir(tools, 0700))
	for _, name := range []string{"rex", "ps", "sleep"} {
		path, err := exec.LookPath(name)
		must(err)
		must(os.Symlink(path, filepath.Join(tools, name)))
	}
	t.Setenv("PATH", tools)
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte("offline=true\nauto_stores=false\nmuxes=['rex','tmux']\ndefault_location='all'\n"), 0600))
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	t.Setenv("TMUX_TMPDIR", root)
	socket := filepath.Join(root, fmt.Sprintf("tmux-%d", os.Getuid()), "default")
	must(os.MkdirAll(filepath.Dir(socket), 0700))
	tmux := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(binary, append([]string{"-S", socket, "-f", "/dev/null"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	bin := filepath.Join(root, ".local", "share", "mise", "installs", "tmux", "3.8", "tmux")
	must(os.MkdirAll(filepath.Dir(bin), 0700))
	copyBinary := func(src, dst string) {
		t.Helper()
		data, err := os.ReadFile(src)
		must(err)
		must(os.WriteFile(dst, data, 0700))
	}
	if installed {
		copyBinary(binary, bin)
	}
	if (&probedTmux{}).Active() {
		t.Fatal("discovery started a tmux server")
	}
	omp := filepath.Join(root, "omp")
	copyBinary(os.Args[0], omp)
	pid := tmux("new-session", "-d", "-s", "native", "-n", "work", "-c", root, "-P", "-F", "#{pane_pid}", omp, "-test.run=^TestTmuxPickerClient$")
	t.Cleanup(func() { _ = exec.Command(binary, "-N", "-S", socket, "kill-server").Run() })
	const id = "10000000-0000-4000-8000-000000000021"
	journal := filepath.Join(root, ".omp", "agent", "sessions", "fixture", id+".jsonl")
	must(os.MkdirAll(filepath.Dir(journal), 0700))
	must(os.WriteFile(journal, fmt.Appendf(nil, `{"type":"title","title":"Routed worker"}
{"type":"session","version":3,"id":%q,"cwd":%q}
{"type":"message","message":{"role":"user","content":"Routed worker"}}
`, id, root), 0600))
	owner, err := strconv.Atoi(pid)
	must(err)
	must(live.StartOMP(id, owner))
	must(os.WriteFile(axdir.StatePath("omp-tui", pid), []byte(id+"\t"+id), 0600))
	tmux("set-option", "-p", "@ax_session", id)
	src := source.Initial[0]
	env := map[string]string{
		"AX_REX_ORIGIN": r.origin, "AX_REX_ORIGIN_SESSION": source.ID, "AX_REX_ORIGIN_WINDOW": src.ID,
		"PATH": os.Getenv("PATH"), "TMUX_TMPDIR": root,
	}
	opts := map[string]any{"command": []string{ax, "pick"}, "shell": "none", "login": false, "env": env, "cwd": root}
	layout := map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch", "options": opts}}
	var popup rexCreatedWindow
	must(r.call("session.new_layer", map[string]any{"session_id": source.ID, "window_id": src.ID, "focus": true,
		"bounds": []float64{0.05, 0.075, 0.9, 0.85}, "layout": layout}, &popup))
	block := popup.Blocks[0]
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "capture", "-b", block, "--trim", "--unwrap").CombinedOutput()
			if strings.Contains(string(out), want) {
				return
			}
			if err != nil || time.Now().After(deadline) {
				t.Fatalf("waiting for %q: %v: %s", want, err, out)
			}
			time.Sleep(40 * time.Millisecond)
		}
	}
	if installed {
		waitFor("native")
	}
	waitFor("Routed worker")
	must(r.run(t.Context(), nil, nil, "send-key", "-b", block, "enter"))
	if !installed {
		waitFor("omp already has Session")
		view, _, err := r.placeView(Location{SessionID: source.ID, Instance: r.generation})
		must(err)
		if len(view.Windows) != 1 || tmux("list-panes", "-a", "-F", "#{pane_pid}") != pid {
			t.Fatal("missing tmux created another terminal")
		}
		return
	}
	waitFor("no connected Rex app")
	const format = "#{window_id}:#{pane_id}:#{pane_pid}"
	original := tmux("display-message", "-p", "-t", "native:", format)
	rows := tmux("list-panes", "-a", "-F", "#{@ax_viewer}:"+format)
	if strings.Count(rows, "\n") != 1 || !strings.HasSuffix(original, ":"+pid) || !strings.Contains(rows, "1:"+original) {
		t.Fatalf("expected one link to the original process, got %q", rows)
	}
	t.Logf("linked tmux window:pane:pid %s in private Rex; app switch refused without a client", original)
	m := NewForConfig(config.Config{Muxes: []string{"rex", "tmux"}})
	inv, err := m.(Inspector).Inventory()
	must(err)
	if len(inv.viewerPanes) != 1 || inv.memberScopes["tmux"] != "tmux:"+socket {
		t.Fatalf("lost private tmux Target or viewer: %v, %+v", inv.memberScopes, inv.viewerPanes)
	}
	target := "tmux::" + tmux("display-message", "-p", "-t", "native:", "#{pane_id}")
	tmux("set-option", "-p", "-t", "native:", "@ax_session", "changed")
	if err := FocusSession(m, &inv, target); err == nil || !strings.Contains(err.Error(), "pane changed") {
		t.Fatalf("accepted a stale pane: %v", err)
	}
	tmux("set-option", "-p", "-t", "native:", "@ax_session", id)
	// The harness adapter is registered in ax, not the mux test binary.
	// Pin the routed identity selected above, then change only its report.
	for i := range inv.Panes {
		if p := &inv.Panes[i]; p.ID == target {
			p.SessionID, p.SessionVerified = id, true
			if !VerifiedOMP(*p, id) {
				t.Fatalf("missing routed OMP owner: %+v", p)
			}
		}
	}
	must(os.WriteFile(axdir.StatePath("omp-tui", pid), []byte(id+"\t10000000-0000-4000-8000-000000000022"), 0600))
	if err := FocusSession(m, &inv, target); err == nil || !strings.Contains(err.Error(), "OMP Session changed") {
		t.Fatalf("accepted changed OMP ownership: %v", err)
	}
}

func TestRexPopupManagedViewer(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_REX_VIEWERS=1 and AX_TEST_BINARY")
	}
	for _, name := range []string{
		"launcher", "unmarked", "isolated", "peer", "lost-focus", "stale-source", "stale-client", "ambiguous-layer", "not-floating", "replaced",
		"switch-popup", "switch-popup-reverse", "switch-same", "switch-direct", "switch-direct-reverse", "switch-direct-same",
		"switch-ambiguous", "switch-replaced", "switch-shared", "switch-refused", "switch-stale",
	} {
		t.Run(name, func(t *testing.T) { testRexManagedVisit(t, ax, name) })
	}
}

// Run the direct visit inside a private tiled terminal so the real picker
// process, foreground, and viewer checks apply without a separate AX build.
func TestRexManagedDirectClient(t *testing.T) {
	if run := os.Getenv("AX_TEST_REX_DIRECT_RUN"); run != "" {
		handled, err := VisitManagedDirect(currentRex(), "fixture", run, "", config.Host{}, nil)
		if !handled {
			t.Fatal("direct visit fell through")
		}
		if err != nil {
			fmt.Println(err)
			// Keep the rejected caller visible for native focus checks.
			_, _ = io.Copy(io.Discard, os.Stdin)
		}
		return
	}
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" {
		t.Skip("AX_TEST_REX_VIEWERS=1 enables isolated Rex servers")
	}
	for _, name := range []string{"unique", "ambiguous", "missing", "stale-id", "native-id", "replaced", "shared"} {
		t.Run(name, func(t *testing.T) { testRexManagedVisit(t, os.Args[0], "switch-direct-label-"+name) })
	}
}

const rexStaleClient = "client:01234567-89ab-cdef-0123-456789abcde1"

// Stock rex do clients can receive client.perform and send client.reply, but
// advertise kind=cli. Project app kinds and labels in the private picker's Lua VM;
// Rex itself enforces attachment, routes actions and maintains native focus.
func rexSelectionClients(t *testing.T, r rexMux, root, source, dst, name string) (string, string) {
	t.Helper()
	start := func(sid, label string) string {
		t.Helper()
		const listen = `
local a = rex.args
local id = assert(rex.call("session.attach", {session_id=rex.session_id})).client_id
local f = assert(io.open(a.ready, "w"))
f:write(id)
f:close()
while true do
  local ev = assert(rex.wait("client_perform_requested", nil, 30))
  local log = assert(io.open(a.log, "a"))
  log:write(id, " ", ev.action, " ", ev.args.session_id, " ", ev.args.window_id, "\n")
  log:close()
  if a.refuse then
    assert(rex.call("client.reply", {call_id=ev.call_id, error={code="refused", message="disabled"}}))
  else
    assert(rex.call("session.attach", {session_id=ev.args.session_id}))
    if ev.args.session_id ~= rex.session_id then
      assert(rex.call("session.detach", {session_id=rex.session_id}))
    end
    assert(rex.call("client.reply", {call_id=ev.call_id, result={}}))
  end
end`
		ready := filepath.Join(root, label)
		args, err := json.Marshal(map[string]any{"ready": ready, "log": filepath.Join(root, "actions"), "refuse": name == "switch-refused"})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(r.exe, "--server", r.endpoint, "--autostart=false", "do", "-s", sid, "-e", listen, "--args", string(args))
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		for until := time.Now().Add(3 * time.Second); time.Now().Before(until); {
			if data, err := os.ReadFile(ready); err == nil && rexNativeID(string(data), "client") {
				return string(data)
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("fixture client did not attach")
		return ""
	}
	app := start(source, "invoker")
	peer := ""
	switch name {
	case "switch-ambiguous", "switch-replaced", "switch-popup", "switch-direct-label-unique",
		"switch-direct-label-ambiguous", "switch-direct-label-native-id", "switch-direct-label-replaced":
		peer = start(source, "peer-app")
	case "switch-shared", "switch-direct-label-shared":
		peer = start(dst, "peer-app")
	}
	label, peerLabel := "desk", "desk"
	if name == "switch-direct-label-unique" {
		peerLabel = "other"
	}
	if name == "switch-direct-label-stale-id" {
		label = rexStaleClient
	}
	replace := name == "switch-replaced" || name == "switch-direct-label-replaced"
	shim := fmt.Sprintf(`#!/bin/bash
args=("$@")
if [[ ${args[*]: -4} == "api call client.list -" ]]; then
  args=(--server %q --autostart=false do -s %q -e 'return assert(rex.call("client.list"))' --args '{}')
fi
for ((i=0; i<$#; i++)); do
  if [[ ${args[i]} == -e ]]; then
    args[i+1]='
local native = rex.call
local replace = %t and rex.args.reuse
if %t and rex.args.reuse then
  local args = rex.args
  local changed = assert(rex.exec{%q, "--server", %q, "--autostart=false", "window", "rename", "-s", args.target_session, args.target, "changed"})
  assert(changed.ok)
end
rex.call = function(method, params)
  local out, err = native(method, params)
  if out and (method == "session.list_clients" or method == "client.list") then
    for _, c in ipairs(out.clients or {}) do
      if (c.client_id == %q and not replace) or (c.client_id == %q and (%t or replace)) then
        c.info.kind = "app"
        c.info.label = c.client_id == %q and %q or %q
      end
    end
  end
  return out, err
end
'"${args[i+1]}"
    break
  fi
done
exec %q "${args[@]}"
`, r.endpoint, source, replace, name == "switch-stale", r.exe, r.endpoint, app, peer, !replace, app, label, peerLabel, r.exe)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rex"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	return app, bin + ":" + os.Getenv("PATH")
}

func testRexManagedVisit(t *testing.T, ax, name string) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rex, err := rexcli.LookPath()
	must(err)
	t.Setenv("PATH", filepath.Dir(rex)+":/usr/bin:/bin")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	root, source, r := privateRexViewer(t)
	src := source.Initial[0]
	loc := Location{Instance: r.generation, SessionID: source.ID, WindowID: src.ID}
	peer := name == "peer" || name == "lost-focus"
	cfg := "offline=true\nauto_stores=false\nmuxes=['rex','tmux']\ndefault_location='all'\n"
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	if peer {
		// The peer and the requester have distinct state roots. The executable
		// named ssh accepts only this fixture's pinned, interactive command.
		bin, err := os.ReadFile(os.Args[0])
		must(err)
		must(os.WriteFile(filepath.Join(root, "ssh"), bin, 0700))
		cfg += fmt.Sprintf("[[host]]\nname='peer'\ntransport='%s/ssh fixture'\nshell='posix'\n", root)
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer"))
	}
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfg), 0600))
	info := managedFixture(t, root)
	if peer {
		report := fmt.Sprintf(`{"schema_version":9,"node_id":"private-peer","sessions":[{"id":"fixture","harness":"fixture","state":"live","managed":true,"managed_run_id":%q}]}`, info.RunID)
		must(os.WriteFile(filepath.Join(root, "report"), []byte(report), 0600))
		if name == "lost-focus" {
			must(os.WriteFile(filepath.Join(root, "hold"), nil, 0600))
		}
	}
	var last string
	wait := func(label string, f func() bool) {
		t.Helper()
		for until := time.Now().Add(6 * time.Second); !f(); {
			if time.Now().After(until) {
				v, _, _ := r.placeView(loc)
				t.Fatalf("timeout: %s: %+v\n%s", label, v, last)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	capture := func(block string) string {
		out, _ := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "capture", "-s", block, "-b", block, "--trim", "--unwrap").CombinedOutput()
		return string(out)
	}
	screen := func(block, text string) {
		t.Helper()
		wait(text, func() bool {
			last = capture(block)
			return strings.Contains(last, text)
		})
	}
	key := func(block, key string) {
		t.Helper()
		must(r.run(t.Context(), nil, nil, "send-key", "-b", block, key))
	}
	check := func(count int) broker.Info {
		t.Helper()
		now, ok := broker.Lookup(info.ID)
		if !ok || !sameViewerRun(info, now) || len(now.Clients) != count || len(broker.List()) != 1 {
			t.Fatalf("expected %d viewers of the original run: %+v", count, now)
		}
		return now
	}
	if strings.HasPrefix(name, "switch-") {
		var other rexCreatedSession
		must(r.run(t.Context(), nil, &other, "new", "other", "--json", "--shell=none", "--", "/bin/cat"))
		direct := strings.HasPrefix(name, "switch-direct") || name == "switch-ambiguous" || name == "switch-replaced"
		if strings.HasSuffix(name, "-reverse") {
			source, other = other, source
		}
		src = source.Initial[0]
		dst, initial := other.ID, other.Initial[0].ID
		if strings.HasSuffix(name, "-same") {
			dst, initial = source.ID, src.ID
		}
		var viewer, split rexCreatedWindow
		must(r.run(t.Context(), nil, &viewer, "window", "new", "-s", dst, "--json", "--shell=none", "--", os.Args[0], "__ax_view", info.ID, info.RunID))
		block := viewer.Blocks[0]
		screen(block, "POPUP-READY")
		pid := check(1).Clients[0]
		// Neither the active tab nor the selected split is the viewer.
		must(r.run(t.Context(), nil, &split, "split", "-s", dst, "-b", block, "--json", "--shell=none", "--", "/bin/cat"))
		must(r.call("session.focus_window", map[string]string{"session_id": dst, "window_id": initial}, nil))
		client, path := rexSelectionClients(t, r, root, source.ID, dst, name)
		// Rex prepends its CLI directory to the terminal environment.
		command := []string{"/usr/bin/env", "PATH=" + path, ax, "pick"}
		labelCase, testDirect := strings.CutPrefix(name, "switch-direct-label-")
		if testDirect {
			selector := "desk"
			switch labelCase {
			case "missing":
				selector = "unknown"
			case "stale-id":
				selector = rexStaleClient
			case "native-id":
				selector = client
			}
			command = []string{"/usr/bin/env", "PATH=" + path, "REX_CLIENT=" + selector,
				"AX_TEST_REX_DIRECT_RUN=" + info.RunID, ax, "-test.run=^TestRexManagedDirectClient$"}
		}
		var picker rexCreatedWindow
		if direct {
			args := []string{"window", "new", "-s", source.ID, "--json", "--shell=none", "--"}
			must(r.run(t.Context(), nil, &picker, append(args, command...)...))
		} else {
			env := map[string]string{"AX_REX_ORIGIN": src.Blocks[0], "AX_REX_ORIGIN_SESSION": source.ID,
				"AX_REX_ORIGIN_WINDOW": src.ID, "AX_REX_CLIENT": client}
			opts := map[string]any{"shell": "none", "login": false, "command": command, "env": env, "cwd": root,
				"exit": map[string]any{"on_completion": true, "quick_exit_threshold_ms": 0}}
			must(r.call("session.new_layer", map[string]any{
				"session_id": source.ID, "window_id": src.ID, "focus": true, "bounds": []float64{0.05, 0.075, 0.9, 0.85},
				"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch", "options": opts}},
			}, &picker))
		}
		pick := picker.Blocks[0]
		if !testDirect {
			screen(pick, "fixture")
			key(pick, "enter")
		}
		wantAction := client + " session.select " + dst + " " + viewer.ID + "\n"
		rejected := true
		switch name {
		case "switch-direct-label-ambiguous":
			wantAction = ""
			screen(pick, "multiple matching Rex apps")
		case "switch-direct-label-missing":
			wantAction = ""
			screen(pick, "no connected Rex app")
		case "switch-ambiguous", "switch-replaced", "switch-stale", "switch-direct-label-stale-id", "switch-direct-label-replaced":
			wantAction = ""
			screen(pick, "not confirmed")
		case "switch-shared", "switch-direct-label-shared":
			wantAction = ""
			screen(pick, "session shared")
		case "switch-refused":
			screen(pick, "Rex focus not confirmed")
		default:
			rejected = false
		}
		if !rejected {
			wait("picker closed", func() bool {
				last = capture(pick)
				v, _, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID})
				return err == nil && !slices.ContainsFunc(v.Windows, func(w rexPlaceWindow) bool { return w.contains(pick) })
			})
		}
		log, _ := os.ReadFile(filepath.Join(root, "actions"))
		if string(log) != wantAction {
			t.Fatalf("app actions: %q, want %q", log, wantAction)
		}
		for _, s := range []rexCreatedSession{source, other} {
			v, _, err := r.placeView(Location{Instance: r.generation, SessionID: s.ID})
			must(err)
			count, active := 1, s.Initial[0].ID
			if rejected && s.ID == source.ID {
				if direct {
					count++
					active = picker.ID
				}
				if !slices.ContainsFunc(v.Windows, func(w rexPlaceWindow) bool { return w.ID == active && w.Focused == pick }) {
					t.Fatalf("rejected selection lost picker focus: %+v", v)
				}
			}
			if s.ID == dst {
				count++
				if !rejected {
					active = viewer.ID
				}
			}
			if len(v.Windows) != count || v.Active != active {
				t.Fatalf("expected %d windows, active %s: %+v", count, active, v)
			}
		}
		_, w, err := r.placeView(Location{Instance: r.generation, SessionID: dst, WindowID: viewer.ID})
		must(err)
		want := block
		if rejected {
			want = split.Blocks[0]
		}
		if name == "switch-stale" && w.Label != "changed" {
			t.Fatal("destination revision did not change")
		}
		if w.Focused != want || !w.contains(block) || check(1).Clients[0] != pid {
			t.Fatalf("viewer replaced or wrong split: %+v", w)
		}
		return
	}
	if name == "launcher" {
		lua, err := os.ReadFile("../muxkeys/rex.lua")
		must(err)
		init := fmt.Appendf(nil, "local config={command=%q,keys={[\"ctrl+s>a\"]={action=\"ax_pick\"}}}\n", ax)
		must(os.WriteFile(filepath.Join(root, "init.lua"), append(init, lua...), 0600))
		must(r.call("server.config_reload", nil, nil))
		// Both unsplit and split direct `ax pick` reuse an already-open verified
		// viewer (zero duplicate viewers), whereas explicit `ax attach` joins inline.
		var original rexCreatedWindow
		must(r.run(t.Context(), nil, &original, "window", "new", "-s", source.ID, "--json", "--shell=none", "--", ax, "attach", info.ID))
		block := original.Blocks[0]
		screen(block, "POPUP-READY")
		must(r.run(t.Context(), nil, nil, "send", "-b", block, "draft"))
		screen(block, "draft")
		first := check(1).Clients[0]
		var unsplit rexCreatedWindow
		must(r.run(t.Context(), nil, &unsplit, "window", "new", "-s", source.ID, "--json", "--shell=none", "--", ax, "pick"))
		screen(unsplit.Blocks[0], "fixture")
		key(unsplit.Blocks[0], "enter")
		wait("unsplit direct pick reuses original", func() bool {
			view, _, err := r.placeView(loc)
			return err == nil && view.Active == original.ID && len(view.Windows) == 2
		})
		check(1)
		var splitHost rexCreatedWindow
		must(r.run(t.Context(), nil, &splitHost, "window", "new", "-s", source.ID, "--json", "--shell=none", "--", "/bin/cat"))
		var splitPick rexCreatedWindow
		must(r.run(t.Context(), nil, &splitPick, "split", "-b", splitHost.Blocks[0], "--json", "--shell=none", "--", ax, "pick"))
		screen(splitPick.Blocks[0], "fixture")
		key(splitPick.Blocks[0], "enter")
		wait("split direct pick reuses original", func() bool {
			view, _, err := r.placeView(loc)
			return err == nil && view.Active == original.ID && len(view.Windows) == 3
		})
		check(1)
		var inline rexCreatedWindow
		must(r.run(t.Context(), nil, &inline, "split", "-b", splitHost.Blocks[0], "--json", "--shell=none", "--", ax, "attach", info.ID))
		screen(inline.Blocks[0], "draft")
		visit := func(from, want, gesture string) {
			t.Helper()
			before, ok := broker.Lookup(info.ID)
			if !ok {
				t.Fatal("missing owner")
			}
			view, _, err := r.placeView(loc)
			must(err)
			count := len(view.Windows)
			must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": from}, nil))
			window := loc
			view, _, err = r.placeView(loc)
			must(err)
			window.WindowID = view.Active
			// Keep the invoking CLI attached just like an app, without enabling
			// Remote Control. Exercise the stock binding, not synthetic env.
			const launch = `assert(rex.call("client.key",{session_id=rex.session_id,block_id=rex.block_id,prefix={"ctrl+s"},
key={key="key_a",mods="",consumed_mods="",text="a",unshifted_codepoint=97,composing=false,action="press"}}).handled)
rex.sleep(15)`
			client := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "do", "-s", source.ID, "-b", from, "-e", launch)
			client.Stderr = os.Stderr
			must(client.Start())
			defer func() { _ = client.Process.Kill(); _ = client.Wait() }()
			var popup string
			wait("Ctrl-s a", func() bool {
				_, w, _ := r.placeView(window)
				popup = w.Focused
				return popup != "" && popup != from
			})
			screen(popup, "fixture")
			key(popup, gesture)
			wait("popup exit", func() bool {
				var w rexPlaceWindow
				view, w, err = r.placeView(window)
				must(err)
				if msg := capture(popup); strings.Contains(msg, "retrying") || strings.Contains(msg, "cannot verify") {
					t.Fatal(msg)
				}
				return !w.contains(popup)
			})
			window.WindowID = view.Active
			_, w, err := r.placeView(window)
			must(err)
			if len(view.Windows) != count || w.Focused != want || len(w.Layers) != 1 || w.Layers[0].Kind != "tiled" {
				t.Fatalf("want existing %s, got %+v", want, view)
			}
			screen(w.Focused, "draft")
			now := check(len(before.Clients))
			slices.Sort(now.Clients)
			slices.Sort(before.Clients)
			if !slices.Equal(now.Clients, before.Clients) {
				t.Fatalf("viewer replaced: %v -> %v", before.Clients, now.Clients)
			}
			t.Logf("%s closed %s; focused %s / %s; clients %v", gesture, popup, view.Active, w.Focused, now.Clients)
		}
		check(2)
		visit(r.origin, block, "enter")
		visit(inline.Blocks[0], inline.Blocks[0], "shift+e")
		// A same-window split outranks an earlier native tab. Keep the
		// wrapper alive after detach to catch matches on stale argv.
		var split rexCreatedWindow
		must(r.run(t.Context(), nil, &split, "split", "-b", inline.Blocks[0], "--json", "--shell=none", "--",
			"/bin/sh", "-c", `"$@"; exec /bin/cat`, "sh", ax, "attach", info.ID))
		wrapped := split.Blocks[0]
		screen(wrapped, "draft")
		check(3)
		visit(wrapped, wrapped, "enter")
		key(inline.Blocks[0], "ctrl+]")
		wait("inline detach", func() bool { now, _ := broker.Lookup(info.ID); return len(now.Clients) == 2 })
		var other rexCreatedWindow
		must(r.run(t.Context(), nil, &other, "split", "-b", wrapped, "--json", "--shell=none", "--", "/bin/cat"))
		visit(other.Blocks[0], wrapped, "shift+e")
		must(r.run(t.Context(), nil, nil, "send", "-b", wrapped, "--", "-safe"))
		screen(block, "draft-safe")
		key(wrapped, "ctrl+]")
		wait("original survives", func() bool { now, _ := broker.Lookup(info.ID); return slices.Equal(now.Clients, []int{first}) })
		visit(wrapped, block, "enter")
		check(1)
		return
	}

	env := map[string]string{"AX_REX_ORIGIN": r.origin, "AX_REX_ORIGIN_SESSION": source.ID, "AX_REX_ORIGIN_WINDOW": src.ID}
	if name == "unmarked" {
		clear(env)
	}
	if name == "stale-source" {
		env["AX_REX_ORIGIN_WINDOW"] = "window:01234567-89ab-cdef-0123-456789abcde1"
	}
	if name == "stale-client" {
		env["AX_REX_CLIENT"] = "client:01234567-89ab-cdef-0123-456789abcde1"
	}
	opts := map[string]any{"command": []string{ax, "pick"}, "shell": "none", "login": false, "env": env, "cwd": root,
		"exit": map[string]any{"on_completion": true, "quick_exit_threshold_ms": 0}}
	layout := map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch", "options": opts}}
	if name == "ambiguous-layer" {
		other := map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell",
			"options": map[string]any{"shell": "none", "command": []string{"/bin/cat"}}}}
		layout = map[string]any{"split": map[string]any{"direction": "vertical", "ratio": 0.8, "before": layout, "after": other}}
	}
	layer := func(layout map[string]any) string {
		t.Helper()
		var popup rexCreatedWindow
		if name == "not-floating" {
			must(r.call("session.new_split", map[string]any{"session_id": source.ID, "anchor_id": r.origin, "direction": "horizontal", "side": "after", "focus": true, "layout": layout}, &popup))
		} else {
			must(r.call("session.new_layer", map[string]any{"session_id": source.ID, "window_id": src.ID, "focus": true,
				"bounds": []float64{0.05, 0.075, 0.9, 0.85}, "layout": layout}, &popup))
		}
		return popup.Blocks[0]
	}
	var excluded []int
	if name == "isolated" {
		var foreign rexCreatedSession
		must(r.run(t.Context(), nil, &foreign, "new", "other", "--json", "--shell=none", "--", ax, "attach", info.ID))
		screen(foreign.Initial[0].Blocks[0], "POPUP-READY")
		floating := layer(map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell",
			"options": map[string]any{"shell": "none", "command": []string{ax, "attach", info.ID}}}})
		screen(floating, "POPUP-READY")
		excluded = check(2).Clients
		must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": r.origin}, nil))
	}
	block := layer(layout)
	screen(block, "fixture")
	if name == "replaced" {
		must(broker.Stop(t.Context(), info.ID, info.RunID))
		info = managedFixture(t, root)
	}
	key(block, "enter")
	switch name {
	case "unmarked", "isolated", "peer":
		wait("popup exit", func() bool {
			_, w, err := r.placeView(loc)
			must(err)
			last = capture(block)
			return !w.contains(block)
		})
		v, _, err := r.placeView(loc)
		must(err)
		if len(v.Windows) != 2 || v.Active == src.ID {
			t.Fatalf("did not open a new tab: %+v", v)
		}
		target := loc
		target.WindowID = v.Active
		_, w, err := r.placeView(target)
		must(err)
		if len(w.Layers) != 1 || w.Layers[0].Kind != "tiled" || w.Focused == block {
			t.Fatalf("expected focused tab outside launcher: %+v", w)
		}
		screen(w.Focused, "POPUP-READY")
		before := check(len(excluded) + 1)
		must(r.run(t.Context(), nil, nil, "send", "-b", w.Focused, "draft"))
		screen(w.Focused, "draft")
		must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": r.origin}, nil))
		repeat := layer(layout)
		screen(repeat, "fixture")
		key(repeat, "shift+e")
		wait("repeat popup exit", func() bool {
			_, current, err := r.placeView(loc)
			must(err)
			last = capture(repeat)
			return !current.contains(repeat)
		})
		v, again, err := r.placeView(target)
		must(err)
		now := check(len(before.Clients))
		slices.Sort(before.Clients)
		slices.Sort(now.Clients)
		if len(v.Windows) != 2 || v.Active != target.WindowID || again.Focused != w.Focused || !slices.Equal(before.Clients, now.Clients) {
			t.Fatalf("repeat did not preserve viewer: %+v, clients %v -> %v", v, before.Clients, now.Clients)
		}
		screen(w.Focused, "draft")
		key(w.Focused, "ctrl+]")
		wait("detached", func() bool { now, _ := broker.Lookup(info.ID); return len(now.Clients) == len(excluded) })
		remaining := check(len(excluded)).Clients
		slices.Sort(remaining)
		slices.Sort(excluded)
		if !slices.Equal(remaining, excluded) {
			t.Fatalf("other terminals changed: %v -> %v", excluded, remaining)
		}
		return
	case "lost-focus":
		wait("SSH started", func() bool {
			last = capture(block)
			now, _ := broker.Lookup(info.ID)
			return len(now.Clients) == 1
		})
		must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": r.origin}, nil))
		must(os.Remove(filepath.Join(root, "hold")))
		screen(block, "focus not confirmed")
		v, w, err := r.placeView(loc)
		must(err)
		check(1)
		t.Setenv("XDG_STATE_HOME", root)
		if len(v.Windows) != 2 || v.Active != src.ID || w.Focused != r.origin || !meta.OpenedAt("peer/fixture").IsZero() {
			t.Fatalf("focus failure stole focus, acknowledged a visit or retried: %+v", v)
		}
		return
	case "replaced":
		screen(block, "changed")
	default:
		screen(block, "not confirmed")
	}
	v, w, err := r.placeView(loc)
	must(err)
	if len(v.Windows) != 1 || v.Active != src.ID || w.Focused != block || !meta.OpenedAt(info.ID).IsZero() {
		t.Fatalf("rejected visit changed focus or recorded success: %+v", v)
	}
	check(0)
}

// Exercise the actual Rex terminal and foreground APIs. Both servers are
// private. SSH talks only to a local pipe, never to a network or user config.
func TestRexViewersNative(t *testing.T) {
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" {
		t.Skip("AX_TEST_REX_VIEWERS=1 enables isolated Rex and tmux servers")
	}
	root, source, r := privateRexViewer(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const transport = `ssh -F /dev/null -o 'ProxyCommand=/usr/bin/tail -n +100' fixture.invalid`
	cfg := "offline=true\nauto_stores=false\nmux='rex'\n"
	for _, name := range []string{"peer", "alias"} {
		cfg += fmt.Sprintf("[[host]]\nname=%q\ntransport=%q\nshell='posix'\n", name, transport)
	}
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfg), 0600))
	h := config.Host{Name: "peer", Transport: transport, Shell: "posix"}
	fields, ep, ok := ResolveHostTransport(h, "")
	if !ok {
		t.Fatal("missing SSH transport")
	}
	cmd := quoteShellArgv(append(fields, h.AXWords("attach", "chat", "--args", "")...))
	m := newCompositeMembers([]compositeMember{{name: "rex", backend: r}, {name: "tmux", backend: tmux{}}})
	visit := func(mx Multiplexer, key, command, endpoint string, wantErr bool) {
		t.Helper()
		handled, err := VisitRexSSH(mx, key, "Same title", "", command, endpoint)
		if !handled || (err != nil) != wantErr {
			t.Fatalf("%s: handled=%v err=%v", key, handled, err)
		}
	}
	active := func(want int) string {
		t.Helper()
		v, _, err := r.placeView(Location{SessionID: source.ID, Instance: r.generation})
		must(err)
		if len(v.Windows) != want {
			t.Fatalf("unexpected viewer count: %d windows, want %d", len(v.Windows), want)
		}
		return v.Active
	}
	visit(r, "peer/chat", cmd, ep, false)
	peer := active(2)
	visit(m, "alias/chat", cmd, ep, false)
	if active(3) == peer {
		t.Fatal("reused another SSH alias")
	}
	visit(m, "peer/chat", cmd, ep, false)
	if active(3) != peer {
		t.Fatal("did not focus the original SSH viewer")
	}
	visit(m, "peer/chat", cmd, "stale", true)
	visit(m, "peer/chat", cmd+"; echo unexpected", ep, true)
	visit(m, "peer/other", cmd, ep, true)
	stale := r
	stale.generation += "stale"
	visit(stale, "peer/chat", cmd, ep, true)
	active(3)
	inv, err := r.Inventory()
	must(err)
	for _, p := range inv.Panes {
		if p.Agent != "" || p.SessionID != "" || p.Tag != "" {
			t.Fatalf("viewer became an agent: %+v", p)
		}
	}

	socket := filepath.Join(root, "tmux.sock")
	tmuxCmd := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-S", socket, "-f", "/dev/null"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	tmuxCmd("new-session", "-d", "-s", "source", "/bin/cat", "-")
	t.Cleanup(func() { _ = exec.Command("tmux", "-N", "-S", socket, "kill-server").Run() })
	tmuxCmd("set-option", "-p", "@ax_session", "chat")
	shell := tmuxCmd("split-window", "-P", "-F", "#{pane_id}", "/bin/sh", "-i")
	targets, err := (tmux{}).inventory(socket)
	must(err)
	selected := Inventory{Scope: "composite:rex+tmux", memberScopes: map[string]string{"rex": inv.Scope, "tmux": targets.Scope}, Windows: map[string]LocationRecord{}}
	for _, p := range inv.Panes {
		selected.Panes = append(selected.Panes, wrapCompositePane("rex", p))
	}
	var agent, sh Pane
	for _, p := range targets.Panes {
		p = wrapCompositePane("tmux", p)
		selected.Panes = append(selected.Panes, p)
		selected.Windows[p.Location.Key()] = LocationRecord{Location: p.Location}
		if p.ID == "tmux::"+shell {
			sh = p
		} else {
			agent = p
		}
	}
	if !sh.Shell() || agent.Tag != "chat" {
		t.Fatalf("invalid source panes: %+v", targets.Panes)
	}
	id, err := FocusLocation(m, &selected, sh.Location)
	must(err)
	viewer := active(4)
	if id != sh.ID || tmuxCmd("display-message", "-p", "-t", "source:", "#{pane_id}") != shell {
		t.Fatal("Target visit changed the active split")
	}
	must(FocusSession(m, &selected, agent.ID))
	if active(4) != viewer || "tmux::"+tmuxCmd("display-message", "-p", "-t", "source:", "#{pane_id}") != agent.ID {
		t.Fatal("Session visit did not reuse the viewer and select the exact pane")
	}
	if _, err := FocusLocation(m, &selected, sh.Location); err == nil {
		t.Fatal("stale Location changed the selected split")
	}
	must(FocusPane(m, &selected, sh))
	if active(4) != viewer || tmuxCmd("display-message", "-p", "-t", "source:", "#{pane_id}") != shell {
		t.Fatal("non-agent visit did not reuse the viewer and select the shell")
	}
	tmuxCmd("set-option", "-w", "-t", "source:", "synchronize-panes", "on")
	if FocusPane(m, &selected, sh) == nil {
		t.Fatal("accepted synchronized tmux input")
	}
	fresh, err := r.Inventory()
	must(err)
	for _, p := range fresh.Panes {
		if p.Location.WindowID == viewer {
			p = wrapCompositePane("rex", p)
			selected.Panes = append(selected.Panes, p)
			selected.Windows[p.Location.Key()] = LocationRecord{Location: p.Location}
			selected.Origin, selected.OriginPane = p.Location, p.ID
		}
	}
	deduplicateTernTmuxViewers(&selected)
	if len(selected.viewerPanes) != 1 || selected.OriginPane != sh.ID || selected.Origin != sh.Location {
		t.Fatalf("Rex viewer leaked or lost tmux origin: %+v", selected)
	}
}

// Exercise default login shells (which run under /usr/bin/login on macOS),
// mixed tiled tabs, external viewers (like Tern on the same run), strict
// revision checks, unrelated UID/cross-client rejection, and safe diagnostics.
func TestRexPopupManagedLoginAndRevision(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_REX_VIEWERS=1 and AX_TEST_BINARY")
	}
	for _, name := range []string{"login-external", "login-reuse", "revision-and-errors"} {
		t.Run(name, func(t *testing.T) { testRexManagedLoginOrRevision(t, ax, name) })
	}
}

func testRexManagedLoginOrRevision(t *testing.T, ax, name string) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rex, err := rexcli.LookPath()
	must(err)
	t.Setenv("PATH", filepath.Dir(rex)+":/usr/bin:/bin")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	root, source, r := privateRexViewer(t)
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte("offline=true\nauto_stores=false\nmuxes=['rex','tmux']\ndefault_location='all'\n"), 0600))
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))

	waitShellReady := func(sid, bid string) {
		t.Helper()
		for until := time.Now().Add(6 * time.Second); ; {
			var p struct {
				Child struct {
					rexProcess
					Path string
				}
				Foreground rexProcess
				LastExit   any `json:"last_exit"`
			}
			if err := r.call("com.superlogical.terminal.process", map[string]string{"session_id": sid, "block_id": bid}, &p); err == nil &&
				p.LastExit == nil && p.Child.PID > 1 && p.Foreground.PID > 1 && p.Foreground.UID == os.Getuid() && p.Foreground.Name != "login" {
				if runtime.GOOS == "darwin" && (p.Child.Name != "login" || p.Child.UID != 0 || p.Child.Path != "/usr/bin/login") {
					t.Fatalf("expected macOS default login shell under /usr/bin/login uid 0, got %+v", p.Child)
				}
				return
			}
			if time.Now().After(until) {
				t.Fatalf("login shell in %s did not reach user foreground", bid)
			}
			time.Sleep(40 * time.Millisecond)
		}
	}

	if name == "revision-and-errors" {
		src := source.Initial[0]
		// Start a second session with its own client to prove cross-client isolation.
		var foreign rexCreatedSession
		must(r.run(t.Context(), nil, &foreign, "new", "other", "--json", "--shell=none", "--", "/bin/cat"))
		var foreignClient struct {
			Client string `json:"client_id"`
		}
		clientHold := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "do", "-s", foreign.ID, "-e", `
			local c = assert(rex.call("session.attach", {session_id=rex.session_id})).client_id
			local f = assert(io.open(rex.args.out, "w"))
			f:write(c)
			f:close()
			rex.sleep(15)
		`, "--args", fmt.Sprintf(`{"out":%q}`, filepath.Join(root, "foreign_client")))
		must(clientHold.Start())
		t.Cleanup(func() { _ = clientHold.Process.Kill(); _ = clientHold.Wait() })
		for until := time.Now().Add(4 * time.Second); ; {
			if data, err := os.ReadFile(filepath.Join(root, "foreign_client")); err == nil && rexNativeID(strings.TrimSpace(string(data)), "client") {
				foreignClient.Client = strings.TrimSpace(string(data))
				break
			}
			if time.Now().After(until) {
				t.Fatal("foreign client did not attach")
			}
			time.Sleep(25 * time.Millisecond)
		}

		// Launch a live floating picker block in source.ID using sleep so its PID is fixed.
		var popup rexCreatedWindow
		must(r.call("session.new_layer", map[string]any{
			"session_id": source.ID, "window_id": src.ID, "focus": true,
			"bounds": []float64{0.05, 0.075, 0.9, 0.85},
			"layout": map[string]any{"block": map[string]any{
				"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch",
				"options": map[string]any{"shell": "none", "login": false, "command": []string{"/bin/sleep", "30"}, "cwd": root},
			}},
		}, &popup))
		pickerBlock := popup.Blocks[0]
		var pickerProc struct {
			Child, Foreground rexProcess
		}
		must(r.call("com.superlogical.terminal.process", map[string]string{"session_id": source.ID, "block_id": pickerBlock}, &pickerProc))
		if pickerProc.Child.PID <= 1 {
			t.Fatalf("missing picker pid: %+v", pickerProc)
		}
		baseArgs := func() map[string]any {
			return map[string]any{
				"instance": r.generation, "session": source.ID, "window": src.ID,
				"origin": src.Blocks[0], "picker": pickerBlock,
				"pid": pickerProc.Child.PID, "uid": os.Getuid(), "client": "",
			}
		}
		call := func(args map[string]any, script string, out any) error {
			return r.request(context.Background(), args, out, "do", "-s", pickerBlock, "-b", pickerBlock, "-e", script, "--args", "-")
		}

		// 1. Cross-client rejection: client attached only to another session must fail.
		crossArgs := baseArgs()
		crossArgs["client"] = foreignClient.Client
		err := call(crossArgs, rexManagedTargets, &struct{}{})
		var re *rexExecError
		if !errors.As(err, &re) || re.script != "client_missing" {
			t.Fatalf("expected client_missing for foreign client, got %v", err)
		}

		// 2. Capture valid targets + revision snapshot.
		var snap struct {
			Revision uint64
			Targets  []rexManagedTarget
		}
		must(call(baseArgs(), rexManagedTargets, &snap))
		if snap.Revision == 0 || len(snap.Targets) != 1 {
			t.Fatalf("unexpected target snapshot: %+v", snap)
		}

		// 3. Strict revision equality: any revision mismatch (higher or changed after mutation)
		// fails closed before new_window and creates no duplicate window.
		viewBefore, _, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID})
		must(err)
		staleArgs := baseArgs()
		staleArgs["revision"] = snap.Revision + 1
		staleArgs["options"] = map[string]any{"command": []string{"/bin/sleep", "10"}, "shell": "none", "login": false, "cwd": root}
		err = call(staleArgs, rexManagedCreate, &rexCreatedWindow{})
		if !errors.As(err, &re) || re.script != "stale_revision" || !rexManagedPreCreateError(re.script) {
			t.Fatalf("expected pre-create stale_revision, got %v", err)
		}
		must(r.call("session.set_window_label", map[string]string{"session_id": source.ID, "window_id": src.ID, "label": "Renamed"}, nil))
		staleArgs["revision"] = snap.Revision
		err = call(staleArgs, rexManagedCreate, &rexCreatedWindow{})
		if !errors.As(err, &re) || re.script != "stale_revision" || !rexManagedPreCreateError(re.script) {
			t.Fatalf("expected strict stale_revision after view change, got %v", err)
		}
		viewAfter, _, err := r.placeView(Location{Instance: r.generation, SessionID: source.ID})
		must(err)
		if len(viewAfter.Windows) != len(viewBefore.Windows) {
			t.Fatalf("stale rejection created a duplicate window: %d -> %d", len(viewBefore.Windows), len(viewAfter.Windows))
		}

		// 4. Launch failure preserves allowlisted RPC status/code without leaking command path.
		failArgs := baseArgs()
		const secretBin = "/nonexistent/private-secret-token-bin"
		failArgs["options"] = map[string]any{"command": []string{secretBin}, "shell": "none", "login": false, "cwd": root}
		err = call(failArgs, rexManagedCreate, &rexCreatedWindow{})
		if !errors.As(err, &re) || re.script != "new_window" || rexManagedPreCreateError(re.script) || !strings.Contains(re.rpc, "code=") || strings.Contains(err.Error(), secretBin) {
			t.Fatalf("unexpected launch error preservation: %v", err)
		}

		// 5. Unrelated UID and strict login-wrapper checks.
		if runtime.GOOS == "darwin" {
			// A freshly created viewer (reuse=false) must never accept a login wrapper.
			var loginWin rexCreatedWindow
			must(r.run(t.Context(), nil, &loginWin, "window", "new", "-s", source.ID, "--focus=false", "--json"))
			waitShellReady(source.ID, loginWin.Blocks[0])
			var lp struct {
				Child, Foreground rexProcess
			}
			must(r.call("com.superlogical.terminal.process", map[string]string{"session_id": source.ID, "block_id": loginWin.Blocks[0]}, &lp))
			strictFocus := baseArgs()
			strictFocus["target"], strictFocus["block"] = loginWin.ID, loginWin.Blocks[0]
			strictFocus["root"], strictFocus["foreground"] = lp.Child.PID, lp.Foreground.PID
			err = call(strictFocus, rexManagedFocus, &struct{ Focused string }{})
			if !errors.As(err, &re) || re.script != "target_process" {
				t.Fatalf("created viewer focus accepted login wrapper: %v", err)
			}

			// Mismatched calling UID must be rejected.
			wrongUID := baseArgs()
			wrongUID["uid"] = os.Getuid() + 1
			err = call(wrongUID, rexManagedTargets, &struct{}{})
			if !errors.As(err, &re) || re.script != "picker_process" && re.script != "origin_process" {
				t.Fatalf("expected process UID rejection for mismatched uid, got %v", err)
			}

			// Actual unrelated UID (setuid root non-login /usr/bin/top) and bare /usr/bin/login
			// without a verified same-user foreground must both fail closed.
			for _, tc := range []struct {
				label string
				argv  []string
			}{
				{"setuid-non-login", []string{"/usr/bin/top", "-l", "0", "-s", "60"}},
				{"unverified-login", []string{"/usr/bin/login"}},
			} {
				var rootSess rexCreatedSession
				must(r.call("session.create", map[string]any{
					"label": tc.label,
					"initial_windows": []map[string]any{
						{"window_label": "src", "layout": map[string]any{"block": map[string]any{
							"flavor":  "com.superlogical.terminal.shell",
							"options": map[string]any{"shell": "none", "login": false, "command": []string{"/bin/cat"}, "cwd": root},
						}}},
						{"window_label": "root", "layout": map[string]any{"block": map[string]any{
							"flavor":  "com.superlogical.terminal.shell",
							"options": map[string]any{"shell": "none", "login": false, "command": tc.argv, "cwd": root},
						}}},
					},
				}, &rootSess))
				rw0, rw1 := rootSess.Initial[0], rootSess.Initial[1]
				for until := time.Now().Add(4 * time.Second); ; {
					var p struct {
						Child    rexProcess
						LastExit any `json:"last_exit"`
					}
					if r.call("com.superlogical.terminal.process", map[string]string{"session_id": rootSess.ID, "block_id": rw1.Blocks[0]}, &p) == nil &&
						p.LastExit == nil && p.Child.PID > 1 && p.Child.UID == 0 {
						break
					}
					if time.Now().After(until) {
						t.Fatalf("%s did not start with uid 0 child", tc.label)
					}
					time.Sleep(25 * time.Millisecond)
				}
				var rPopup rexCreatedWindow
				must(r.call("session.new_layer", map[string]any{
					"session_id": rootSess.ID, "window_id": rw0.ID, "focus": true,
					"bounds": []float64{0.05, 0.075, 0.9, 0.85},
					"layout": map[string]any{"block": map[string]any{
						"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch",
						"options": map[string]any{"shell": "none", "login": false, "command": []string{"/bin/sleep", "30"}, "cwd": root},
					}},
				}, &rPopup))
				var rpp struct{ Child rexProcess }
				must(r.call("com.superlogical.terminal.process", map[string]string{"session_id": rootSess.ID, "block_id": rPopup.Blocks[0]}, &rpp))
				rArgs := map[string]any{
					"instance": r.generation, "session": rootSess.ID, "window": rw0.ID,
					"origin": rw0.Blocks[0], "picker": rPopup.Blocks[0],
					"pid": rpp.Child.PID, "uid": os.Getuid(), "client": "",
				}
				err = r.request(context.Background(), rArgs, &struct{}{}, "do", "-s", rPopup.Blocks[0], "-b", rPopup.Blocks[0], "-e", rexManagedTargets, "--args", "-")
				if !errors.As(err, &re) || re.script != "target_process" {
					t.Fatalf("%s tiled tab was not rejected with target_process: %v", tc.label, err)
				}
				// Also verify rejecting it as the picker's origin block.
				var rPopup2 rexCreatedWindow
				must(r.call("session.new_layer", map[string]any{
					"session_id": rootSess.ID, "window_id": rw1.ID, "focus": true,
					"bounds": []float64{0.05, 0.075, 0.9, 0.85},
					"layout": map[string]any{"block": map[string]any{
						"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch",
						"options": map[string]any{"shell": "none", "login": false, "command": []string{"/bin/sleep", "30"}, "cwd": root},
					}},
				}, &rPopup2))
				var rpp2 struct{ Child rexProcess }
				must(r.call("com.superlogical.terminal.process", map[string]string{"session_id": rootSess.ID, "block_id": rPopup2.Blocks[0]}, &rpp2))
				rArgs2 := map[string]any{
					"instance": r.generation, "session": rootSess.ID, "window": rw1.ID,
					"origin": rw1.Blocks[0], "picker": rPopup2.Blocks[0],
					"pid": rpp2.Child.PID, "uid": os.Getuid(), "client": "",
					"options": map[string]any{"command": []string{"/bin/sleep", "10"}, "shell": "none", "login": false, "cwd": root},
				}
				err = r.request(context.Background(), rArgs2, &rexCreatedWindow{}, "do", "-s", rPopup2.Blocks[0], "-b", rPopup2.Blocks[0], "-e", rexManagedCreate, "--args", "-")
				if !errors.As(err, &re) || re.script != "origin_process" || !rexManagedPreCreateError(re.script) {
					t.Fatalf("%s origin was not rejected with pre-create origin_process: %v", tc.label, err)
				}
			}
		}
		return
	}

	// Mixed tiled tabs: default login shells (macOS /usr/bin/login uid 0),
	// a direct non-login terminal, and an exited tiled block.
	var loginSess rexCreatedSession
	must(r.run(t.Context(), nil, &loginSess, "new", "login-main", "--json"))
	win1 := loginSess.Initial[0]
	originBlock := win1.Blocks[0]
	waitShellReady(loginSess.ID, originBlock)
	var win2 rexCreatedWindow
	must(r.run(t.Context(), nil, &win2, "window", "new", "-s", loginSess.ID, "--focus=false", "--json"))
	waitShellReady(loginSess.ID, win2.Blocks[0])
	var winDirect rexCreatedWindow
	must(r.run(t.Context(), nil, &winDirect, "window", "new", "-s", loginSess.ID, "--focus=false", "--json", "--shell=none", "--", "/bin/cat"))
	var winExited rexCreatedWindow
	must(r.call("session.new_window", map[string]any{
		"session_id": loginSess.ID, "focus": false,
		"layout": map[string]any{"block": map[string]any{
			"flavor":  "com.superlogical.terminal.shell",
			"options": map[string]any{"shell": "none", "login": false, "command": []string{"/bin/sh", "-c", "exit 0"}, "exit": map[string]any{"on_completion": false}},
		}},
	}, &winExited))
	for until := time.Now().Add(3 * time.Second); ; {
		var p struct {
			LastExit any `json:"last_exit"`
		}
		if r.call("com.superlogical.terminal.process", map[string]string{"session_id": loginSess.ID, "block_id": winExited.Blocks[0]}, &p) == nil && p.LastExit != nil {
			break
		}
		if time.Now().After(until) {
			t.Fatal("exited tiled tab did not exit")
		}
		time.Sleep(25 * time.Millisecond)
	}
	const baseWindows = 4

	lua, err := os.ReadFile("../muxkeys/rex.lua")
	must(err)
	init := fmt.Appendf(nil, "local config={command=%q,keys={[\"ctrl+s>a\"]={action=\"ax_pick\"}}}\n", ax)
	must(os.WriteFile(filepath.Join(root, "init.lua"), append(init, lua...), 0600))
	must(r.call("server.config_reload", nil, nil))

	info := managedFixture(t, root)
	loc := Location{Instance: r.generation, SessionID: loginSess.ID, WindowID: win1.ID}
	var last string
	wait := func(label string, f func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); !f(); {
			if time.Now().After(until) {
				v, _, _ := r.placeView(loc)
				t.Fatalf("timeout: %s: %+v\n%s", label, v, last)
			}
			time.Sleep(35 * time.Millisecond)
		}
	}
	capture := func(block string) string {
		out, _ := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "capture", "-s", block, "-b", block, "--trim", "--unwrap").CombinedOutput()
		return string(out)
	}
	screen := func(block, text string) {
		t.Helper()
		wait(text, func() bool {
			last = capture(block)
			return strings.Contains(last, text)
		})
	}
	key := func(block, k string) {
		t.Helper()
		must(r.run(t.Context(), nil, nil, "send-key", "-b", block, k))
	}
	openPopup := func(from string) (string, func()) {
		t.Helper()
		must(r.call("session.focus_block", map[string]string{"session_id": loginSess.ID, "block_id": from}, nil))
		v, _, err := r.placeView(loc)
		must(err)
		winLoc := loc
		winLoc.WindowID = v.Active
		const launch = `assert(rex.call("client.key",{session_id=rex.session_id,block_id=rex.block_id,prefix={"ctrl+s"},
key={key="key_a",mods="",consumed_mods="",text="a",unshifted_codepoint=97,composing=false,action="press"}}).handled)
rex.sleep(15)`
		client := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "do", "-s", loginSess.ID, "-b", from, "-e", launch)
		client.Stderr = os.Stderr
		must(client.Start())
		stop := func() { _ = client.Process.Kill(); _ = client.Wait() }
		var popup string
		wait("Ctrl-s a popup", func() bool {
			_, w, _ := r.placeView(winLoc)
			popup = w.Focused
			return popup != "" && popup != from
		})
		screen(popup, "fixture")
		return popup, stop
	}

	if name == "login-external" {
		// 1. With 0 broker clients (create-only path), Enter from default macOS login shell
		// must create and focus a new main tab.
		popup, stop := openPopup(originBlock)
		key(popup, "enter")
		wait("popup exit after 0-client create", func() bool {
			_, w, err := r.placeView(loc)
			must(err)
			if msg := capture(popup); strings.Contains(msg, "not confirmed") || strings.Contains(msg, "cannot verify") {
				t.Fatal(msg)
			}
			return !w.contains(popup)
		})
		stop()
		v0, _, err := r.placeView(loc)
		must(err)
		if len(v0.Windows) != baseWindows+1 || v0.Active == win1.ID || v0.Active == win2.ID || v0.Active == winDirect.ID || v0.Active == winExited.ID {
			t.Fatalf("0-client Enter did not open new main tab: %+v", v0)
		}
		tab0Loc := loc
		tab0Loc.WindowID = v0.Active
		_, tab0Win, err := r.placeView(tab0Loc)
		must(err)
		screen(tab0Win.Focused, "POPUP-READY")
		key(tab0Win.Focused, "ctrl+]")
		wait("0-client viewer detached", func() bool {
			now, ok := broker.Lookup(info.ID)
			return ok && len(now.Clients) == 0
		})
		wait("0-client tab closed", func() bool {
			v, _, err := r.placeView(loc)
			return err == nil && len(v.Windows) == baseWindows
		})

		// 2. Attach an external viewer outside Rex (simulating a live Tern attachment to the same run).
		extCmd := exec.Command(ax, "__ax_view", info.ID, info.RunID)
		extEnv := make([]string, 0, len(os.Environ()))
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "REX_") || strings.HasPrefix(kv, "AX_REX_") || strings.HasPrefix(kv, "TERM_PROGRAM=") {
				continue
			}
			extEnv = append(extEnv, kv)
		}
		extCmd.Env = extEnv
		extPTY, err := pty.Start(extCmd)
		must(err)
		go io.Copy(io.Discard, extPTY)
		t.Cleanup(func() {
			_ = extCmd.Process.Kill()
			_ = extPTY.Close()
			_ = extCmd.Wait()
		})
		wait("external viewer attached", func() bool {
			now, ok := broker.Lookup(info.ID)
			return ok && len(now.Clients) == 1 && now.Clients[0] == extCmd.Process.Pid
		})

		// First Enter from default macOS login shell (targets + create path across mixed tiled tabs)
		// must create and focus a new main tab.
		popup, stop = openPopup(originBlock)
		key(popup, "enter")
		wait("popup exit after create", func() bool {
			_, w, err := r.placeView(loc)
			must(err)
			if msg := capture(popup); strings.Contains(msg, "not confirmed") || strings.Contains(msg, "cannot verify") {
				t.Fatal(msg)
			}
			return !w.contains(popup)
		})
		stop()
		v, _, err := r.placeView(loc)
		must(err)
		if len(v.Windows) != baseWindows+1 || v.Active == win1.ID || v.Active == win2.ID || v.Active == winDirect.ID || v.Active == winExited.ID {
			t.Fatalf("expected new main tab focused, got %+v", v)
		}
		tabLoc := loc
		tabLoc.WindowID = v.Active
		_, tabWin, err := r.placeView(tabLoc)
		must(err)
		if len(tabWin.Layers) != 1 || tabWin.Layers[0].Kind != "tiled" || tabWin.Focused == popup {
			t.Fatalf("expected tiled main tab outside popup, got %+v", tabWin)
		}
		viewerBlock := tabWin.Focused
		screen(viewerBlock, "POPUP-READY")
		must(r.run(t.Context(), nil, nil, "send", "-b", viewerBlock, "draft"))
		screen(viewerBlock, "draft")
		afterCreate, ok := broker.Lookup(info.ID)
		if !ok || !sameViewerRun(info, afterCreate) || len(afterCreate.Clients) != 2 || !slices.Contains(afterCreate.Clients, extCmd.Process.Pid) {
			t.Fatalf("expected external + Rex viewer, got %+v", afterCreate)
		}

		// Repeated Enter and E from default login shell reuse only the verified local tab.
		for _, gesture := range []string{"enter", "shift+e"} {
			popup, stop = openPopup(originBlock)
			key(popup, gesture)
			wait("popup exit on "+gesture, func() bool {
				_, w, err := r.placeView(loc)
				must(err)
				if msg := capture(popup); strings.Contains(msg, "not confirmed") || strings.Contains(msg, "cannot verify") {
					t.Fatal(msg)
				}
				return !w.contains(popup)
			})
			stop()
			v, _, err = r.placeView(loc)
			must(err)
			_, focusedWin, err := r.placeView(tabLoc)
			must(err)
			now, ok := broker.Lookup(info.ID)
			slices.Sort(now.Clients)
			slices.Sort(afterCreate.Clients)
			if !ok || len(v.Windows) != baseWindows+1 || v.Active != tabLoc.WindowID || focusedWin.Focused != viewerBlock || !slices.Equal(now.Clients, afterCreate.Clients) {
				t.Fatalf("%s did not reuse verified local tab: view=%+v clients=%v->%v", gesture, v, afterCreate.Clients, now.Clients)
			}
			screen(viewerBlock, "draft")
		}

		// Detach the Rex tab; external viewer stays connected; next Enter creates a fresh tab.
		key(viewerBlock, "ctrl+]")
		wait("rex viewer detached", func() bool {
			now, ok := broker.Lookup(info.ID)
			return ok && slices.Equal(now.Clients, []int{extCmd.Process.Pid})
		})
		popup, stop = openPopup(originBlock)
		key(popup, "enter")
		wait("popup exit after recreate", func() bool {
			_, w, err := r.placeView(loc)
			must(err)
			if msg := capture(popup); strings.Contains(msg, "not confirmed") || strings.Contains(msg, "cannot verify") {
				t.Fatal(msg)
			}
			return !w.contains(popup)
		})
		stop()
		v, _, err = r.placeView(loc)
		must(err)
		if v.Active == win1.ID || v.Active == win2.ID || v.Active == winDirect.ID || v.Active == winExited.ID || v.Active == tabLoc.WindowID {
			t.Fatalf("expected fresh tab after detach, got %+v", v)
		}
		now, ok := broker.Lookup(info.ID)
		if !ok || len(now.Clients) != 2 || !slices.Contains(now.Clients, extCmd.Process.Pid) {
			t.Fatalf("expected external + fresh Rex viewer, got %+v", now)
		}
		return
	}

	// login-reuse: ax attach running inside a default macOS login shell tab is reused by Enter and E.
	attachCmd := fmt.Sprintf("HOME=%s XDG_STATE_HOME=%s XDG_CONFIG_HOME=%s AX_CONFIG=%s %s attach %s",
		quoteShellArgv([]string{root}), quoteShellArgv([]string{root}), quoteShellArgv([]string{root}),
		quoteShellArgv([]string{os.Getenv("AX_CONFIG")}), quoteShellArgv([]string{ax}), quoteShellArgv([]string{info.ID}))
	must(r.run(t.Context(), nil, nil, "send", "-b", win2.Blocks[0], attachCmd))
	key(win2.Blocks[0], "enter")
	screen(win2.Blocks[0], "POPUP-READY")
	must(r.run(t.Context(), nil, nil, "send", "-b", win2.Blocks[0], "login-draft"))
	screen(win2.Blocks[0], "login-draft")
	before, ok := broker.Lookup(info.ID)
	if !ok || len(before.Clients) != 1 {
		t.Fatalf("expected 1 viewer inside login shell, got %+v", before)
	}
	for _, gesture := range []string{"enter", "shift+e"} {
		popup, stop := openPopup(originBlock)
		key(popup, gesture)
		wait("popup exit on "+gesture, func() bool {
			_, w, err := r.placeView(loc)
			must(err)
			if msg := capture(popup); strings.Contains(msg, "not confirmed") || strings.Contains(msg, "cannot verify") {
				t.Fatal(msg)
			}
			return !w.contains(popup)
		})
		stop()
		v, _, err := r.placeView(loc)
		must(err)
		win2Loc := loc
		win2Loc.WindowID = win2.ID
		_, w2, err := r.placeView(win2Loc)
		must(err)
		now, ok := broker.Lookup(info.ID)
		if !ok || len(v.Windows) != baseWindows || v.Active != win2.ID || w2.Focused != win2.Blocks[0] || !slices.Equal(now.Clients, before.Clients) {
			t.Fatalf("%s did not reuse login-shell tab: view=%+v clients=%v->%v", gesture, v, before.Clients, now.Clients)
		}
		screen(win2.Blocks[0], "login-draft")
	}
}
