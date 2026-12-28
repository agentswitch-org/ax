//go:build darwin || linux

package mux

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestTmuxPopupIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "socket")
	if socket, pid, sid := tmuxPopupAddress(path + ",b,123,4"); socket != path+",b" || pid != 123 || sid != "$4" {
		t.Fatalf("lost socket or session: %q %d %q", socket, pid, sid)
	}
	for _, addr := range []string{"", "default,123,4", path + ",123", path + ",123,4:5", path + ",x,4"} {
		if _, pid, _ := tmuxPopupAddress(addr); pid != 0 {
			t.Fatalf("accepted invalid tmux address %q", addr)
		}
	}
	jobs := "Job 0: exec ax pick [fd=3, pid=1234, status=0]\nJob 1: echo pid=123 [fd=9, pid=12, status=0]"
	if !tmuxPickerJob(jobs, 1234) || tmuxPickerJob(jobs, 123) {
		t.Fatal("popup ownership did not require exact job PID")
	}
	t.Setenv("TMUX", fmt.Sprintf("%s,%d,0", path, os.Getppid()))
	t.Setenv("TMUX_PANE", "%1")
	t.Setenv("AX_ORIGIN_TMUX_PANE", "")
	if handled, err := VisitTmuxManaged(tmux{}, "", "", config.Host{}, nil); handled || err != nil {
		t.Fatal("claimed ordinary pane")
	}
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TERM_PROGRAM", "rex")
	if TmuxPicker() {
		t.Fatal("claimed outer terminal")
	}
}

func TestTmuxPopupManagedViewer(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TMUX") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TMUX=1 and AX_TEST_BINARY")
	}
	for _, name := range []string{"launcher", "run", "peer", "nested", "stale-origin", "changed-origin", "shared-client", "grouped", "linked"} {
		t.Run(name, func(t *testing.T) { testTmuxManagedVisit(t, ax, name) })
	}
}

func testTmuxManagedVisit(t *testing.T, ax, name string) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	binary, err := exec.LookPath("tmux")
	must(err)
	root, err := os.MkdirTemp("/tmp", "ax-popup-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", root+"/ax.toml")
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	must(os.Mkdir(root+"/bin", 0700))
	must(os.Symlink(ax, root+"/bin/ax"))
	must(os.Symlink(binary, root+"/bin/tmux"))
	cfg := "offline=true\nauto_stores=false\ndefault_location='all'\n"
	peer := name == "peer"
	if peer {
		// TestMain's isolated ssh transport accepts only this exact run.
		must(os.Symlink(os.Args[0], root+"/ssh"))
		cfg += fmt.Sprintf("mux='tmux'\n[[host]]\nname='peer'\ntransport='%s/ssh fixture'\nshell='posix'\n", root)
		t.Setenv("XDG_STATE_HOME", root+"/peer")
	} else {
		// Match the child environment and check discovery paths without dialing.
		t.Setenv("XDG_RUNTIME_DIR", root)
		for _, candidate := range herdrSocketCandidates() {
			if info, err := os.Stat(candidate); err == nil && info.Mode()&os.ModeSocket != 0 {
				t.Skip("cannot isolate mux=all from other Herdr sockets")
			}
		}
		cfg += "mux='all'\n"
	}
	must(os.WriteFile(root+"/ax.toml", []byte(cfg), 0600))
	var info broker.Info
	if name != "run" {
		info = managedFixture(t, root)
	}
	if peer {
		report := fmt.Sprintf(`{"schema_version":9,"node_id":"private-peer","sessions":[{"id":"fixture","harness":"fixture","state":"live","managed":true,"managed_run_id":%q}]}`, info.RunID)
		must(os.WriteFile(root+"/report", []byte(report), 0600))
	}
	cmd := func(args ...string) *exec.Cmd {
		c := exec.Command(binary, append([]string{"-S", root + "/private", "-f", "/dev/null"}, args...)...)
		c.Dir = root
		c.Env = []string{"HOME=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root, "XDG_RUNTIME_DIR=" + root,
			"AX_CONFIG=" + root + "/ax.toml", "PATH=" + root + "/bin:/usr/bin:/bin", "SHELL=/bin/sh", "TERM=xterm-256color",
			"REX_SERVER=unix://" + root + "/rex.sock", "TMUX_TMPDIR=" + root, "TMPDIR=" + root}
		return c
	}
	tm := func(args ...string) string {
		t.Helper()
		out, err := cmd(args...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = cmd("kill-server").Run() })
	source := "exec ax attach fixture"
	switch name {
	case "peer", "linked":
		source = "exec cat"
	case "run":
		source = "exec ax " + quoteShellArgv(popupFixtureRun(t))
	case "nested":
		source = `unset TMUX TMUX_PANE; exec tmux -S ` + root + `/inner -f /dev/null new-session 'exec ax attach fixture'`
		t.Cleanup(func() { _ = cmd("-S", root+"/inner", "kill-server").Run() })
	}
	tm("new-session", "-ds", "source", "-x", "150", "-y", "40", source)
	tm("set", "-g", "prefix", "C-s")
	output := root + "/client"
	attach := func(session string, capture bool) *os.File {
		c := cmd("attach", "-t", session)
		terminal, err := pty.StartWithSize(c, &pty.Winsize{Cols: 150, Rows: 40})
		must(err)
		var w io.Writer = io.Discard
		if capture {
			file, err := os.Create(output)
			must(err)
			t.Cleanup(func() { file.Close() })
			w = file
		}
		go func() { _, _ = io.Copy(w, terminal) }()
		t.Cleanup(func() { terminal.Close(); _ = c.Process.Kill(); _ = c.Wait() })
		return terminal
	}
	terminal := attach("source", true)
	key := func(keys string) { _, err := terminal.WriteString(keys); must(err) }
	frame := func() string {
		data, err := os.ReadFile(output)
		must(err)
		return view.StripANSI(string(data))
	}
	wait := func(label string, ready func() bool) {
		t.Helper()
		for until := time.Now().Add(6 * time.Second); !ready(); {
			if time.Now().After(until) {
				text := frame()
				t.Fatalf("timeout: %s; jobs=%q windows=%q\n%s", label, tm("show-messages", "-J"), tm("list-windows", "-a"), text[max(0, len(text)-2500):])
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	clients := func() []int {
		now, ok := broker.Lookup(info.ID)
		if !ok || !sameViewerRun(info, now) || len(broker.List()) != 1 {
			t.Fatalf("managed run changed: %+v", now)
		}
		slices.Sort(now.Clients)
		return now.Clients
	}
	const active = "#{client_pid} #{session_id} #{window_id} #{pane_id} #{pane_pid}"
	focused := func(session string) string { return tm("list-clients", "-t", session, "-F", active) }
	wait("attached client", func() bool { return focused("source") != "" })
	original := focused("source")
	var first int
	if name == "run" {
		wait("managed launch", func() bool {
			var ok bool
			info, ok = broker.Lookup("fixture")
			return ok
		})
	}
	if !peer && name != "linked" {
		wait("initial viewer", func() bool { return len(clients()) == 1 && strings.Contains(frame(), "POPUP-READY") })
		first = clients()[0]
		key("draft")
		wait("original draft", func() bool { return strings.Contains(frame(), "draft") })
	}
	if name == "launcher" {
		// Both unsplit and split direct `ax pick` reuse an already-open verified
		// viewer in the calling client (zero duplicate viewers), whereas explicit
		// `ax attach` still joins inline in a split.
		unsplit := tm("new-window", "-t", "source:", "-P", "-F", "#{pane_id}", "exec ax pick")
		wait("unsplit direct picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", unsplit), "fixture") })
		key("\r")
		wait("unsplit direct reuse", func() bool {
			return focused("source") == original && slices.Equal(clients(), []int{first}) && !strings.Contains(tm("list-panes", "-s", "-t", "source", "-F", "#{pane_id}"), unsplit)
		})
		splitPick := tm("split-window", "-t", strings.Fields(original)[3], "-P", "-F", "#{pane_id}", "exec ax pick")
		wait("split direct picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitPick), "fixture") })
		key("\r")
		wait("split direct reuse", func() bool {
			return focused("source") == original && slices.Equal(clients(), []int{first}) && !strings.Contains(tm("list-panes", "-s", "-t", "source", "-F", "#{pane_id}"), splitPick)
		})
		inline := tm("split-window", "-t", strings.Fields(original)[3], "-P", "-F", "#{pane_id}", "exec ax attach fixture")
		wait("explicit split attach", func() bool {
			return len(clients()) == 2 && strings.Contains(tm("capture-pane", "-pt", inline), "draft")
		})
		key("\x1d")
		wait("inline detach", func() bool { return focused("source") == original && slices.Equal(clients(), []int{first}) })
	}
	other := "other"
	switch name {
	case "shared-client":
		other = "source"
	case "grouped":
		tm("new-session", "-ds", other, "-t", "source")
	case "linked":
		tm("new-session", "-ds", other, "exec ax attach fixture")
		wait("linked viewer", func() bool { return len(clients()) == 1 })
		tm("link-window", "-ds", "other:", "-t", "source:")
	default:
		tm("new-session", "-ds", other, "exec cat")
	}
	attach(other, false)
	wait("second attached client", func() bool { return strings.Count(tm("list-clients"), "\n") == 1 })
	untouched := focused(other)
	panes := func() string {
		return tm("list-panes", "-s", "-t", "source", "-F", "#{window_id} #{pane_id} #{pane_pid}")
	}
	visit := func(gesture, want string) string {
		t.Helper()
		launch, closeFlag := "exec ax pick", "-E"
		if gesture == "E" {
			launch, closeFlag = "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick", "-EE"
		}
		if name == "stale-origin" {
			launch = "exec env AX_ORIGIN_TMUX_PANE=%999999 ax pick"
		}
		tm("bind", "a", "display-popup", closeFlag, "-d", "#{pane_current_path}", "-h", "85%", "-w", "90%", launch)
		offset := len(frame())
		key("\x13a")
		wait("Ctrl-s a picker", func() bool { return strings.Contains(frame()[offset:], "fixture") })
		if name == "changed-origin" {
			tm("new-window", "-t", "source:", "exec cat")
		}
		before, inventory, origin := clients(), panes(), focused("source")
		key(gesture)
		if want == "reject" {
			wait("popup rejection", func() bool { return strings.Contains(frame()[offset:], "cannot verify tmux") })
			if !slices.Equal(before, clients()) || focused(other) != untouched || panes() != inventory || focused("source") != origin {
				t.Fatal("rejected launcher changed clients, focus or panes")
			}
			return ""
		}
		wait("popup exit", func() bool { return !strings.Contains(tm("show-messages", "-J"), "ax pick") })
		got := strings.Fields(focused("source"))
		now := clients()
		if !slices.Equal(got[:2], strings.Fields(original)[:2]) || focused(other) != untouched {
			t.Fatal("changed client or session")
		}
		if want == "new" {
			pid, err := strconv.Atoi(got[4])
			must(err)
			remaining := strings.Replace(panes()+"\n", strings.Join(got[2:], " ")+"\n", "", 1)
			if len(now) != len(before)+1 || slices.Contains(before, pid) || !slices.Contains(now, pid) ||
				remaining != inventory+"\n" || got[2] == strings.Fields(origin)[2] {
				t.Fatalf("expected one new window, got %v, clients %v -> %v, panes %q -> %q", got, before, now, inventory, panes())
			}
			for _, old := range before {
				if !slices.Contains(now, old) {
					t.Fatalf("existing viewer %d replaced", old)
				}
			}
		} else if got[3] != want || !slices.Equal(now, before) || panes() != inventory {
			t.Fatalf("wanted pane %s, got %v, clients %v -> %v, panes %q -> %q", want, got, before, now, inventory, panes())
		}
		if peer && want == "new" {
			wait("peer PTY", func() bool { return strings.Contains(tm("capture-pane", "-pt", got[3]), "POPUP-READY") })
			key("draft")
		}
		wait("retained draft", func() bool { return strings.Contains(tm("capture-pane", "-pt", got[3]), "draft") })
		t.Logf("%q: popup closed; focused %s:%s.%s, root %s, viewers %v", gesture, got[1], got[2], got[3], got[4], now)
		return got[3]
	}
	origin := strings.Fields(original)[3]
	switch name {
	case "stale-origin", "changed-origin", "shared-client", "grouped", "linked":
		visit("\r", "reject")
		return
	case "peer", "nested":
		created := visit("\r", "new")
		tm("select-window", "-t", "source:"+strings.Fields(original)[2])
		visit("E", created)
		return
	case "run":
		visit("\r", origin)
		tm("new-window", "-t", "source:", "exec cat")
		visit("E", origin)
		return
	}

	visit("\r", origin)
	// The shell stays alive after detachment. Its PID is not the viewer PID.
	shell := tm("new-window", "-t", "source:", "-P", "-F", "#{pane_id}", "ax attach fixture; exec cat")
	wait("second viewer", func() bool { return len(clients()) == 2 && strings.Contains(tm("capture-pane", "-pt", shell), "draft") })
	split := tm("split-window", "-t", shell, "-P", "-F", "#{pane_id}", "exec cat")
	visit("E", shell)  // current window beats the first native window
	visit("\r", shell) // origin wins over the earlier viewer
	tm("select-pane", "-t", split)
	third := tm("new-window", "-t", "source:", "-P", "-F", "#{window_id}", "exec cat")
	visit("E", origin) // stable native order when neither is in this window
	tm("set-option", "-p", "-t", origin, "remain-on-exit", "on")
	key("\x1d")
	wait("original detach", func() bool { return len(clients()) == 1 && !slices.Contains(clients(), first) })
	wait("retained dead pane before viewer", func() bool {
		order := tm("list-panes", "-s", "-t", "source", "-F", "#{pane_id} #{pane_dead}")
		return strings.HasPrefix(order, origin+" 1\n"+shell+" 0\n")
	})
	tm("select-window", "-t", "source:"+third)
	visit("\r", shell) // inactive split in another window
	key("\x1d")
	wait("wrapper detach", func() bool { return len(clients()) == 0 })
	tm("set-option", "-p", "-t", shell, "@ax_session", "fixture")
	// A disconnected shell with a stale tag and a real viewer in another
	// attached session must not prevent a new local window.
	tm("new-window", "-d", "-t", "other:", "exec ax attach fixture")
	wait("foreign viewer", func() bool { return len(clients()) == 1 })
	foreign := clients()[0]
	created := visit("\r", "new")
	tm("select-window", "-t", "source:"+third)
	visit("E", created)
	key("\x1d")
	wait("independent detach", func() bool { return slices.Equal(clients(), []int{foreign}) })

	// A viewer in an UNATTACHED session on the same tmux server IS reachable by
	// our sole attached client: popup Enter switches our client there without
	// creating a duplicate viewer or touching `other`'s attached client.
	detPane := tm("new-session", "-ds", "detached", "-P", "-F", "#{pane_id}", "exec ax attach fixture")
	wait("detached viewer", func() bool { return len(clients()) == 2 })
	detBefore := clients()
	tm("bind", "a", "display-popup", "-EE", "-d", "#{pane_current_path}", "-h", "85%", "-w", "90%", "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick")
	offset := len(frame())
	key("\x13a")
	wait("cross-session popup", func() bool { return strings.Contains(frame()[offset:], "fixture") })
	key("\r")
	wait("cross-session popup exit", func() bool { return !strings.Contains(tm("show-messages", "-J"), "ax pick") })
	if got := strings.Fields(focused("detached")); len(got) != 5 || got[0] != strings.Fields(original)[0] || got[3] != detPane ||
		!slices.Equal(clients(), detBefore) || focused(other) != untouched {
		t.Fatalf("cross-session reuse failed: detached=%q original=%q wantPane=%s clients=%v->%v other=%q",
			focused("detached"), original, detPane, detBefore, clients(), focused(other))
	}
	wait("cross-session draft", func() bool { return strings.Contains(tm("capture-pane", "-pt", detPane), "draft") })
	key("\x1d")
	wait("detached cleanup", func() bool { return slices.Equal(clients(), []int{foreign}) })
}
