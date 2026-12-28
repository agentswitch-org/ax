//go:build darwin || linux

package mux

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/creack/pty"
)

func TestTernManagedDispatch(t *testing.T) {
	clearMuxHost(t)
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "7")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(t.TempDir(), "missing.sock"))
	t.Setenv("AX_ORIGIN_TERN_PANE", "")
	m := NewForConfig(config.Config{Mux: "all"})
	check := func(m Multiplexer, claim bool) {
		t.Helper()
		handled, err := VisitTernManaged(m, "fixture", "stale", config.Host{}, nil)
		if handled != claim || claim != errors.Is(err, errTernPicker) || !claim && err != nil {
			t.Fatalf("handled=%v, err=%v; want launcher=%v", handled, err, claim)
		}
	}
	check(m, false) // plain ax pick
	t.Setenv("AX_ORIGIN_TERN_PANE", "3")
	check(m, true) // vanished socket, even in mux=all
	check(&probedTern{}, true)
	check(none{}, true)
	t.Setenv("TMUX", "nested,123,0")
	check(m, false)
	t.Setenv("TMUX", "")
	t.Setenv("TERM_PROGRAM", "rex")
	check(m, false)
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_WINDOW_KEY", "another")
	check(m, true)
	t.Setenv("TERN_PANE", "@focused")
	check(m, true)
	t.Setenv("TERN_PANE_SOCKET", "")
	check(m, true)
}

func TestTernManagedSourceAndTarget(t *testing.T) {
	const raw = `{"sessions":[{"id":1,"shown":true,"tabs":[
		{"id":2,"shown":true,"blocks":[{"id":3,"live":true},{"id":4,"live":true,"focused":true,"pip":{"owner":3,"stashed":null}}]},
		{"id":5,"shown":false,"blocks":[{"id":6,"live":true,"focused":true}]}]}]}`
	for _, tc := range []struct{ old, new string }{
		{"", ""}, {`"owner":3`, `"owner":6`}, {`"owner":3`, `"owner":0`},
		{`"stashed":null`, `"stashed":"left"`}, {`"shown":false`, `"shown":true`},
		{`"id":3,"live":true`, `"id":3,"live":false`}, {`"id":3`, `"id":3,"focused":true`},
		{`"id":4`, `"id":4,"hibernated":true`}, {`"id":1,"shown":true`, `"id":1,"shown":false`},
		{`,"pip":{"owner":3,"stashed":null}`, ""},
	} {
		var s ternSnapshot
		if err := json.Unmarshal([]byte(strings.Replace(raw, tc.old, tc.new, 1)), &s); err != nil {
			t.Fatal(err)
		}
		src, err := s.pickerSource("4", "3")
		if tc.old != "" {
			if err == nil {
				t.Fatalf("accepted stale source after %q -> %q", tc.old, tc.new)
			}
			continue
		}
		dst := ternResult{Session: 1, Tab: 5, Block: 6}
		if err != nil || src != (ternResult{Session: 1, Tab: 2, Block: 4}) || !s.managedTab(dst) || s.managedTab(src) {
			t.Fatalf("source=%+v, err=%v", src, err)
		}
		tab := &s.Sessions[0].Tabs[1]
		tab.Blocks[0].PIP = &ternPIP{Owner: 3}
		if s.managedTab(dst) {
			t.Fatal("accepted floating viewer")
		}
		tab.Blocks[0].PIP = nil
		tab.Blocks = append(tab.Blocks, ternBlock{ID: 7, Live: true})
		if s.managedTab(dst) {
			t.Fatal("accepted split viewer")
		}
	}
}

// The stock daemon exposes the same split, float and focus operations as the
// launcher. Headless `tern serve` has no TERN_PANE_SOCKET or daemon inventory.
func TestTernPopupManagedViewer(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TERN_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TERN_VIEWERS=1 and AX_TEST_BINARY")
	}
	for _, name := range []string{"local", "run", "shell", "isolated", "cross-parent", "peer", "not-floating", "stale-origin", "replaced"} {
		t.Run(name, func(t *testing.T) { testTernManagedVisit(t, ax, name) })
	}
}

func testTernManagedVisit(t *testing.T, ax, name string) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exe, err := exec.LookPath("tern")
	must(err)
	clearMuxHost(t)
	root, err := os.MkdirTemp("/tmp", "ax-tern-viewer-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	socket := filepath.Join(root, "daemon.sock")
	cfgPath := filepath.Join(root, "ax.toml")
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TMUX_TMPDIR", "TMPDIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("TERN_CONFIG_DIR", filepath.Join(root, "tern"))
	t.Setenv("TERN_DAEMON_SOCKET", socket)
	t.Setenv("AX_ORIGIN_TERN_PANE", "")
	t.Setenv("AX_SESSION_ID", "")
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	cfg := "offline=true\nauto_stores=false\nmux='tern'\ndefault_location='all'\nmux_binding_history=false\n"
	if name == "peer" {
		// The mux test executable accepts only the exact pinned SSH invocation
		// and joins a distinct private broker. No network or user SSH settings.
		bin, err := os.ReadFile(os.Args[0])
		must(err)
		must(os.WriteFile(filepath.Join(root, "ssh"), bin, 0700))
		cfg += fmt.Sprintf("[[host]]\nname='peer'\ntransport='%s/ssh fixture'\nshell='posix'\n", root)
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "peer"))
	}
	must(os.WriteFile(cfgPath, []byte(cfg), 0600))
	var info broker.Info
	if name != "run" {
		info = managedFixture(t, root)
	}
	if name == "peer" {
		report := fmt.Sprintf(`{"schema_version":9,"node_id":"private-peer","sessions":[{"id":"fixture","harness":"fixture","state":"live","managed":true,"managed_run_id":%q}]}`, info.RunID)
		must(os.WriteFile(filepath.Join(root, "report"), []byte(report), 0600))
	}
	server := exec.Command(exe, "daemon", "--socket", socket)
	server.Dir = root
	server.Env = []string{"HOME=" + root, "PATH=/usr/bin:/bin", "SHELL=/bin/sh", "TMPDIR=" + root, "TERN_DAEMON_SOCKET=" + socket,
		"TERN_CONFIG_DIR=" + os.Getenv("TERN_CONFIG_DIR"), "XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root}
	must(server.Start())
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop", "--socket", socket)
		stop.Env = server.Env
		if stop.Run() != nil {
			_ = server.Process.Kill()
		}
		_ = server.Wait()
	})
	tm := ternMux{socket: socket, exe: exe}
	var last string
	wait := func(label string, ready func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); !ready(); {
			if time.Now().After(deadline) {
				t.Fatalf("timeout: %s\n%s", label, last)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	wait("private daemon", func() bool { _, err := tm.instance(); return err == nil })
	action := func(verb string, args ...string) ternResult {
		t.Helper()
		result, err := tm.action(verb, args...)
		must(err)
		return result
	}
	snapshot := func() *ternSnapshot {
		t.Helper()
		s, err := tm.snapshot()
		must(err)
		return s
	}
	screen := func(block uint64, text string) {
		t.Helper()
		wait(text, func() bool {
			raw, err := tm.output(t.Context(), "capture", ternID(block))
			must(err)
			last = string(raw)
			return strings.Contains(last, text)
		})
	}
	source := action("new", "session", "Source", "--cwd", root, "--", "/bin/cat")
	command := func(marker string, args ...string) []string {
		cmd := []string{"--cwd", root, "--", "/usr/bin/env", "HOME=" + root, "AX_CONFIG=" + cfgPath, "XDG_CONFIG_HOME=" + root,
			"XDG_STATE_HOME=" + root, "AX_ORIGIN_TERN_PANE=" + marker, "PATH=/usr/bin:/bin", "TERN_EXE=" + exe}
		return append(cmd, args...)
	}
	tab := func(args ...string) ternResult {
		cmd := append(command("", ax), args...)
		return action("new", append([]string{"tab", ternID(source.Session)}, cmd...)...)
	}
	split := func(origin, marker string, args ...string) ternResult {
		return action("split", append([]string{origin, "right"}, command(marker, args...)...)...)
	}
	tabs := func(s *ternSnapshot) []ternTab {
		t.Helper()
		parent, _, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(source.Session)})
		must(err)
		return parent.Tabs
	}
	var clients []int
	check := func() {
		t.Helper()
		now, ok := broker.Lookup(info.ID)
		if !ok || !sameViewerRun(info, now) || len(broker.List()) != 1 || len(now.Clients) != len(clients) {
			t.Fatalf("expected original owner and %d viewers, got %+v", len(clients), now)
		}
		for _, pid := range clients {
			if !slices.Contains(now.Clients, pid) {
				t.Fatalf("viewer %d replaced: %v", pid, now.Clients)
			}
		}
	}
	visit := func(from, want ternResult, gesture string) ternResult {
		t.Helper()
		origin := ternID(from.Block)
		action("focus", origin)
		before := snapshot()
		opened := meta.OpenedAt(info.ID)
		marker := origin
		if name == "stale-origin" {
			marker = "999"
		}
		popup := split(origin, marker, ax, "pick")
		block := ternID(popup.Block)
		if name != "not-floating" {
			action("pip", block, "--over", origin, "--corner", "tr")
		}
		action("focus", block)
		screen(popup.Block, "fixture")
		if name == "replaced" {
			must(broker.Stop(t.Context(), info.ID, info.RunID))
			info = managedFixture(t, root)
		}
		action("send", block, "keys", gesture)
		if name == "not-floating" || name == "stale-origin" || name == "replaced" {
			want := "cannot verify Tern picker"
			if name == "replaced" {
				want = "changed"
			}
			screen(popup.Block, want)
			s := snapshot()
			if shown, _ := s.shownBlock(); shown != popup || len(tabs(s)) != len(tabs(before)) || !meta.OpenedAt(info.ID).Equal(opened) {
				t.Fatal("rejected visit changed focus, opened a tab or acknowledged the Session")
			}
			check()
			return ternResult{}
		}
		wait("popup exit", func() bool {
			// Without a GUI client the daemon retains successfully exited
			// blocks, including their last frame and float geometry.
			s := snapshot()
			if !s.ids[popup.Block] {
				return true
			}
			_, current, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(source.Session), WindowID: ternID(from.Tab)})
			must(err)
			for _, b := range current.Blocks {
				if b.ID == popup.Block && b.Exited != nil {
					if *b.Exited != 0 || tm.managedPID(b.ID) != 0 {
						t.Fatalf("picker did not exit cleanly: %+v", b)
					}
					return true
				}
			}
			raw, _ := tm.output(t.Context(), "capture", block)
			last = string(raw)
			return false
		})
		if snapshot().ids[popup.Block] {
			action("close", block)
		}
		after := snapshot()
		dst, _ := after.shownBlock()
		if want.Block != 0 {
			if dst != want || len(tabs(after)) != len(tabs(before)) {
				t.Fatalf("wanted existing %+v; focused %+v, tabs %+v", want, dst, tabs(after))
			}
			screen(dst.Block, "draft")
		} else {
			if dst.Session != source.Session || !after.managedTab(dst) || before.ids[dst.Tab] || before.ids[dst.Block] ||
				len(tabs(after)) != len(tabs(before))+1 || !after.ids[source.Block] {
				t.Fatalf("wrong Target or duplicate: %+v", dst)
			}
			screen(dst.Block, "POPUP-READY")
			pid := tm.managedPID(dst.Block)
			if slices.Contains(clients, pid) {
				t.Fatalf("focused foreign viewer %d", pid)
			}
			clients = append(clients, pid)
			if name == "peer" {
				checkManagedFocus(t, info, pid)
			}
		}
		check()
		t.Logf("%s closed popup %d; focused %+v; clients %v", gesture, popup.Block, dst, clients)
		return dst
	}
	draft := func(dst ternResult) {
		t.Helper()
		action("send", ternID(dst.Block), "text", "draft")
		screen(dst.Block, "draft")
	}
	switch name {
	case "local":
		// Both unsplit and split direct `ax pick` reuse an already-open verified
		// viewer (zero duplicate viewers), whereas explicit `ax attach` joins inline.
		first := tab("attach", info.ID)
		action("focus", ternID(first.Block))
		screen(first.Block, "POPUP-READY")
		clients = append(clients, tm.managedPID(first.Block))
		check()
		draft(first)
		unsplit := tab("pick")
		action("focus", ternID(unsplit.Block))
		screen(unsplit.Block, "fixture")
		action("send", ternID(unsplit.Block), "keys", "enter")
		wait("unsplit direct pick reuses first", func() bool {
			after, err := tm.snapshot()
			if err != nil {
				return false
			}
			shown, _ := after.shownBlock()
			_, b, findErr := after.find(after.paneID(unsplit.Block))
			last = fmt.Sprintf("shown=%+v want=%+v unsplitRunning=%v", shown, first, findErr == nil && b.running())
			return shown == first && (findErr != nil || !b.running())
		})
		check()
		splitHost := action("new", append([]string{"tab", ternID(source.Session)}, command("", "/bin/cat")...)...)
		splitPick := split(ternID(splitHost.Block), "", ax, "pick")
		action("focus", ternID(splitPick.Block))
		screen(splitPick.Block, "fixture")
		action("send", ternID(splitPick.Block), "keys", "enter")
		wait("split direct pick reuses first", func() bool {
			after, err := tm.snapshot()
			if err != nil {
				return false
			}
			shown, _ := after.shownBlock()
			_, b, findErr := after.find(after.paneID(splitPick.Block))
			last = fmt.Sprintf("shown=%+v want=%+v splitPickRunning=%v", shown, first, findErr == nil && b.running())
			return shown == first && (findErr != nil || !b.running())
		})
		check()
		second := split(ternID(splitHost.Block), "", ax, "attach", info.ID)
		action("focus", ternID(second.Block))
		screen(second.Block, "draft")
		clients = append(clients, tm.managedPID(second.Block))
		check()
		visit(source, first, "enter")
		visit(second, second, "shift+e")
		other := split(ternID(second.Block), "", "/bin/cat")
		visit(other, second, "enter")
	case "run":
		run := tab(popupFixtureRun(t)...)
		screen(run.Block, "POPUP-READY")
		info, _ = broker.Lookup("fixture")
		clients = append(clients, tm.managedPID(run.Block))
		check()
		draft(run)
		visit(source, run, "enter")
	case "shell":
		wrapped := split(ternID(source.Block), "", "/bin/sh", "-c", `"$@"; exec /bin/cat`, "sh", ax, "attach", info.ID)
		screen(wrapped.Block, "POPUP-READY")
		now, _ := broker.Lookup(info.ID)
		clients = now.Clients
		if len(clients) != 1 || clients[0] == tm.managedProcess(wrapped.Block).Child.PID {
			t.Fatalf("missing shell wrapper: %+v", now)
		}
		draft(wrapped)
		visit(source, wrapped, "enter")
		action("send", ternID(wrapped.Block), "keys", "ctrl+]")
		wait("wrapper disconnected", func() bool { now, _ := broker.Lookup(info.ID); return len(now.Clients) == 0 })
		clients = nil
		check()
		fresh := visit(source, ternResult{}, "enter")
		visit(source, fresh, "shift+e")
	case "cross-parent":
		// A live tiled viewer in ANOTHER Tern project/session of the SAME Tern
		// window IS reachable by the invoking client and MUST be reused/focused
		// from both unsplit and split origins in Source without duplicating.
		otherSess := action("new", append([]string{"session", "Other"}, command("", ax, "attach", info.ID)...)...)
		screen(otherSess.Block, "POPUP-READY")
		clients = append(clients, tm.managedPID(otherSess.Block))
		check()
		draft(otherSess)
		visit(source, otherSess, "enter")
		splitA := action("new", append([]string{"tab", ternID(source.Session)}, command("", "/bin/cat")...)...)
		splitB := split(ternID(splitA.Block), "", "/bin/cat")
		visit(splitB, otherSess, "shift+e")
	case "isolated", "peer":
		if name == "isolated" {
			// External client outside this Tern window, floating PIP, and nested
			// PTY viewers must NOT be reused; create a fresh tab in Source instead.
			extCmd := exec.Command(ax, "__ax_view", info.ID, info.RunID)
			extCmd.Env = []string{"HOME=" + root, "XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root, "AX_CONFIG=" + cfgPath, "TERM=xterm-256color"}
			extPTY, err := pty.Start(extCmd)
			must(err)
			go io.Copy(io.Discard, extPTY)
			t.Cleanup(func() { _ = extCmd.Process.Kill(); _ = extPTY.Close(); _ = extCmd.Wait() })
			wait("external client", func() bool {
				now, ok := broker.Lookup(info.ID)
				return ok && slices.Contains(now.Clients, extCmd.Process.Pid)
			})
			clients = append(clients, extCmd.Process.Pid)
			floating := split(ternID(source.Block), "", ax, "attach", info.ID)
			action("pip", ternID(floating.Block), "--over", ternID(source.Block), "--corner", "bl")
			screen(floating.Block, "POPUP-READY")
			clients = append(clients, tm.managedPID(floating.Block))
			check()
			// script runs the viewer as a descendant, but on another PTY.
			nested := []string{"/usr/bin/script", "-q", "/dev/null", ax, "attach", info.ID}
			if runtime.GOOS == "linux" {
				nested = []string{"/usr/bin/script", "-q", "-c", quoteShellArgv([]string{ax, "attach", info.ID}), "/dev/null"}
			}
			ptyBlk := split(ternID(source.Block), "", nested...)
			screen(ptyBlk.Block, "POPUP-READY")
			now, _ := broker.Lookup(info.ID)
			if len(now.Clients) != 3 {
				t.Fatalf("missing nested viewer: %+v", now)
			}
			clients = now.Clients
		}
		fresh := visit(source, ternResult{}, "enter")
		draft(fresh)
		visit(source, fresh, "shift+e")
	default:
		if name == "stale-origin" {
			live := tab("attach", info.ID)
			screen(live.Block, "POPUP-READY")
			clients = append(clients, tm.managedPID(live.Block))
		}
		visit(source, ternResult{}, "enter")
	}
}
