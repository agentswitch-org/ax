//go:build darwin || linux

package mux

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func zshIntegrationPath(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("../../integrations/zsh/ax.zsh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeZshRC(t *testing.T, dir string) {
	t.Helper()
	rc := fmt.Sprintf("PS1='ZSH_READY> '\nPS2='ZSH_CONT> '\nsource %s\n", quoteShellArgv([]string{zshIntegrationPath(t)}))
	if err := os.WriteFile(filepath.Join(dir, ".zshrc"), []byte(rc), 0600); err != nil {
		t.Fatal(err)
	}
}

type ptyCapture struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (c *ptyCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *ptyCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return view.StripANSI(c.buf.String())
}

func (c *ptyCapture) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.buf.Reset()
}

func checkSplitProvenance(t *testing.T, info broker.Info, pid int, muxPrefix, paneSubstr string) {
	t.Helper()
	r := broker.LookupClients(t.Context(), info.Harness, info.ID, info.RunID)
	if r == nil || r.LastVisit == nil || r.LastVisit.PID != pid || r.LastVisit.RunID != info.RunID || r.LastVisit.Kind != "tty" {
		t.Fatalf("unexpected split visit for viewer %d: %+v", pid, r)
	}
	if !strings.HasPrefix(r.LastVisit.Location, muxPrefix) || !strings.Contains(r.LastVisit.Location, paneSubstr) {
		t.Fatalf("split viewer lost provenance: location=%q, want prefix %q containing %q", r.LastVisit.Location, muxPrefix, paneSubstr)
	}
}

func waitSocketState(t *testing.T, path string, wantExists bool) {
	t.Helper()
	for until := time.Now().Add(4 * time.Second); ; {
		_, err := os.Lstat(path)
		if (err == nil) == wantExists {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("timeout waiting for socket %s exists=%v (last err=%v)", path, wantExists, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// TestSplitHandoffProtocolAndGuards verifies the real zsh zle -F socket hook
// against trySplitHandoff: opt-in mux scoping, nested client provenance,
// draft/PS2/job/isearch protection, strict validation, abort-on-revalidate,
// successful in-place attach, detach back to shell, repeat, and cleanup.
func TestSplitHandoffProtocolAndGuards(t *testing.T) {
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.MkdirTemp("/tmp", "ax-sh-unit-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(os.Args[0], filepath.Join(binDir, "ax")))
	writeZshRC(t, root)
	dir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(dir) })

	startZsh := func(extraEnv ...string) (*exec.Cmd, *os.File, *ptyCapture, string) {
		t.Helper()
		cmd := exec.Command(zshBin, "-i")
		cmd.Dir = root
		env := []string{
			"HOME=" + root, "ZDOTDIR=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root,
			"PATH=" + binDir + ":/usr/bin:/bin", "TERM=xterm-256color",
		}
		cmd.Env = append(env, extraEnv...)
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 30, Cols: 120})
		must(err)
		cap := &ptyCapture{}
		go func() { _, _ = io.Copy(cap, f) }()
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		for until := time.Now().Add(4 * time.Second); !strings.Contains(cap.String(), "ZSH_READY>"); {
			if time.Now().After(until) {
				t.Fatalf("zsh prompt did not appear: %q", cap.String())
			}
			time.Sleep(25 * time.Millisecond)
		}
		return cmd, f, cap, filepath.Join(dir, strconv.Itoa(cmd.Process.Pid)+".sock")
	}

	// 1. Plain non-mux shell and Zellij-nested-in-Rex do not arm a handoff socket.
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"plain", nil},
		{"zellij-in-rex", []string{"TERM_PROGRAM=rex", "REX_BLOCK=block:01234567-89ab-cdef-0123-456789abcde1", "ZELLIJ_PANE_ID=7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, f, _, sock := startZsh(tc.env...)
			time.Sleep(120 * time.Millisecond)
			if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%s unexpectedly armed socket %s", tc.name, sock)
			}
			_, _ = f.WriteString("exit\r")
			_ = cmd.Wait()
		})
	}

	// 2. Nested tmux inside Rex: inner tmux provenance wins; outer Rex is rejected.
	info := managedFixture(t, root)
	const (
		fakeRexBlock = "block:01234567-89ab-cdef-0123-456789abcde2"
		fakeTmuxSrv  = "/tmp/fake-nested.sock,4242"
		fakeTmuxPane = "%9"
	)
	cmd, f, cap, sock := startZsh(
		"TERM_PROGRAM=rex", "REX_BLOCK="+fakeRexBlock, "REX_SERVER=unix:///tmp/outer-rex.sock",
		"TMUX="+fakeTmuxSrv+",0", "TMUX_PANE="+fakeTmuxPane,
	)
	waitSocketState(t, sock, true)
	st, err := os.Lstat(sock)
	must(err)
	if st.Mode().Perm()&0077 != 0 {
		t.Fatalf("socket mode %o exposes group/other", st.Mode().Perm())
	}
	pid := cmd.Process.Pid
	visit := &popupVisit{owner: info}
	goodOrigin := splitOrigin{Mux: "tmux", Server: fakeTmuxSrv, Origin: fakeTmuxPane, RootPID: pid, FgPID: pid}

	waitOutput := func(want string) {
		t.Helper()
		for until := time.Now().Add(4 * time.Second); !strings.Contains(cap.String(), want); {
			if time.Now().After(until) {
				t.Fatalf("timeout waiting for %q in %q", want, cap.String())
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	assertStderrAlive := func(tag string) {
		t.Helper()
		cap.Reset()
		_, err := f.WriteString("print -u2 " + tag + "\r")
		must(err)
		// Match the command's actual stderr output on its own line (not just the echoed input).
		waitOutput("\r\n" + tag + "\r\n")
		waitOutput("ZSH_READY>")
		waitSocketState(t, sock, true)
	}

	// Verify stderr survives an actual interactive line-finish + re-arm cycle.
	assertStderrAlive("STDERR_AFTER_LINE_FINISH")

	// Outer Rex provenance and wrong tmux server/pane must fail closed with REJECT.
	for _, bad := range []splitOrigin{
		{Mux: "rex", Server: "unix:///tmp/outer-rex.sock", Origin: fakeRexBlock, RootPID: pid, FgPID: pid},
		{Mux: "tmux", Server: "/tmp/other.sock,4242", Origin: fakeTmuxPane, RootPID: pid, FgPID: pid},
		{Mux: "tmux", Server: fakeTmuxSrv, Origin: "%10", RootPID: pid, FgPID: pid},
	} {
		handled, err := trySplitHandoff(bad, visit, splitHandoffHooks{})
		if !handled || !errors.Is(err, errSplitHandoffRejected) {
			t.Fatalf("bad origin %+v: handled=%v err=%v", bad, handled, err)
		}
	}

	// Revalidation failure aborts cleanly without launching anything and leaves socket armed.
	staleErr := errors.New("layout changed")
	handled, err := trySplitHandoff(goodOrigin, visit, splitHandoffHooks{
		Revalidate: func() error { return staleErr },
	})
	if !handled || !errors.Is(err, staleErr) {
		t.Fatalf("revalidation abort: handled=%v err=%v", handled, err)
	}
	if now, ok := broker.Lookup(info.ID); !ok || len(now.Clients) != 0 {
		t.Fatalf("aborted handoff attached a client: %+v", now)
	}

	// Oversized / unbounded frames in both Phase 1 and Phase 2 must be dropped promptly.
	{
		c, err := net.DialTimeout("unix", sock, time.Second)
		must(err)
		_ = c.SetDeadline(time.Now().Add(time.Second))
		_, _ = c.Write([]byte(strings.Repeat("A", 4096)))
		buf := make([]byte, 64)
		n, _ := c.Read(buf)
		_ = c.Close()
		if n != 0 {
			t.Fatalf("oversized phase-1 frame got unexpected reply %q", buf[:n])
		}
	}
	{
		c, err := net.DialTimeout("unix", sock, time.Second)
		must(err)
		_ = c.SetDeadline(time.Now().Add(time.Second))
		must(writeSplitLines(c, splitHandoffProto, "PROBE", "tmux", fakeTmuxSrv, "", fakeTmuxPane, strconv.Itoa(os.Geteuid()), strconv.Itoa(pid)))
		r := bufio.NewReader(c)
		line, err := readSplitLine(r)
		must(err)
		if line != "READY" {
			t.Fatalf("expected READY before phase-2 oversize test, got %q", line)
		}
		_, _ = c.Write([]byte("VIEW\n" + strings.Repeat("B", 1024)))
		reply, _ := readSplitLine(r)
		_ = c.Close()
		if reply == "ACCEPTED" {
			t.Fatal("accepted oversized phase-2 frame")
		}
	}

	// Protocol rejects generic/arbitrary actions or malformed Session ID / run directly on the socket.
	for _, payload := range [][]string{
		{"EVAL", "echo pwned", info.RunID},
		{"EXEC", "/bin/sh", info.RunID},
		{"RUN", info.ID, info.RunID},
		{"VIEW", "-badflag", info.RunID},
		{"VIEW", "a/b", info.RunID},
		{"VIEW", info.ID, "not-32-hex"},
	} {
		c, err := net.DialTimeout("unix", sock, time.Second)
		must(err)
		must(writeSplitLines(c, splitHandoffProto, "PROBE", "tmux", fakeTmuxSrv, "", fakeTmuxPane, strconv.Itoa(os.Geteuid()), strconv.Itoa(pid)))
		r := bufio.NewReader(c)
		line, err := readSplitLine(r)
		must(err)
		if line != "READY" {
			t.Fatalf("expected READY, got %q", line)
		}
		must(writeSplitLines(c, payload...))
		reply, _ := readSplitLine(r)
		_ = c.Close()
		if reply == "ACCEPTED" {
			t.Fatalf("accepted invalid payload %v", payload)
		}
	}
	assertStderrAlive("STDERR_AFTER_CALLBACKS")

	// Pretyped draft returns BUSY (handled=false, err=nil) and stays completely untouched.
	cap.Reset()
	_, err = f.WriteString("echo KEEP_MY_DRAFT")
	must(err)
	waitOutput("KEEP_MY_DRAFT")
	if handled, err := trySplitHandoff(goodOrigin, visit, splitHandoffHooks{}); handled || err != nil {
		t.Fatalf("draft: handled=%v err=%v; want safe BUSY fallback", handled, err)
	}
	cap.Reset()
	_, err = f.WriteString("\r")
	must(err)
	waitOutput("KEEP_MY_DRAFT\r\n")
	waitOutput("ZSH_READY>")
	waitSocketState(t, sock, true)

	// PS2 continuation returns BUSY and stays intact.
	cap.Reset()
	_, err = f.WriteString("if true; then\r")
	must(err)
	waitOutput("ZSH_CONT>")
	waitSocketState(t, sock, true)
	if handled, err := trySplitHandoff(goodOrigin, visit, splitHandoffHooks{}); handled || err != nil {
		t.Fatalf("PS2: handled=%v err=%v; want safe BUSY fallback", handled, err)
	}
	cap.Reset()
	_, err = f.WriteString("echo PS2_DONE; fi\r")
	must(err)
	waitOutput("PS2_DONE\r\n")
	waitOutput("ZSH_READY>")
	waitSocketState(t, sock, true)

	// Active background job returns BUSY.
	cap.Reset()
	_, err = f.WriteString("/bin/sleep 30 &\r")
	must(err)
	waitOutput("ZSH_READY>")
	waitSocketState(t, sock, true)
	if handled, err := trySplitHandoff(goodOrigin, visit, splitHandoffHooks{}); handled || err != nil {
		t.Fatalf("bg job: handled=%v err=%v; want safe BUSY fallback", handled, err)
	}
	cap.Reset()
	_, err = f.WriteString("kill %1; wait\r")
	must(err)
	waitOutput("ZSH_READY>")
	waitSocketState(t, sock, true)

	// Incremental search (Ctrl-R) returns BUSY.
	cap.Reset()
	_, err = f.WriteString("\x12")
	must(err)
	waitOutput("bck-i-search")
	if handled, err := trySplitHandoff(goodOrigin, visit, splitHandoffHooks{}); handled || err != nil {
		t.Fatalf("isearch: handled=%v err=%v; want safe BUSY fallback", handled, err)
	}
	_, err = f.WriteString("\x07")
	must(err)
	time.Sleep(80 * time.Millisecond)

	// Successful handoff -> detach returns shell -> repeat handoff!
	for attempt := 1; attempt <= 2; attempt++ {
		cap.Reset()
		var confirmedPID int
		handled, err := trySplitHandoff(goodOrigin, visit, splitHandoffHooks{
			Confirm: func(vpid int) error {
				confirmedPID = vpid
				return nil
			},
		})
		if !handled || err != nil || confirmedPID <= 1 {
			t.Fatalf("attempt %d: handled=%v err=%v pid=%d", attempt, handled, err, confirmedPID)
		}
		waitOutput("POPUP-READY")
		now, ok := broker.Lookup(info.ID)
		if !ok || !sameViewerRun(info, now) || !slices.Equal(now.Clients, []int{confirmedPID}) {
			t.Fatalf("attempt %d: unexpected broker state %+v", attempt, now)
		}
		if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("attempt %d: socket still present while viewer active", attempt)
		}
		// Detach with Ctrl+] and verify the underlying zsh returns and re-arms.
		_, err = f.Write([]byte{0x1d})
		must(err)
		for until := time.Now().Add(4 * time.Second); ; {
			now, ok := broker.Lookup(info.ID)
			if ok && len(now.Clients) == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("attempt %d: viewer did not detach", attempt)
			}
			time.Sleep(25 * time.Millisecond)
		}
		waitSocketState(t, sock, true)
		cap.Reset()
		marker := fmt.Sprintf("SHELL_RETURNED_%d", attempt)
		_, err = f.WriteString("echo " + marker + "\r")
		must(err)
		waitOutput(marker)
		waitOutput("ZSH_READY>")
		waitSocketState(t, sock, true)
		assertStderrAlive(fmt.Sprintf("STDERR_AFTER_DETACH_%d", attempt))
	}

	// Re-sourcing ax.zsh interactively must keep stderr intact and leave handoff working.
	cap.Reset()
	_, err = f.WriteString("source " + quoteShellArgv([]string{zshIntegrationPath(t)}) + "\r")
	must(err)
	waitOutput("ZSH_READY>")
	waitSocketState(t, sock, true)
	assertStderrAlive("STDERR_AFTER_RESOURCE")
	handled, err = trySplitHandoff(goodOrigin, visit, splitHandoffHooks{})
	if !handled || err != nil {
		t.Fatalf("handoff after re-source failed: handled=%v err=%v", handled, err)
	}
	waitOutput("POPUP-READY")
	_, err = f.Write([]byte{0x1d})
	must(err)
	for until := time.Now().Add(4 * time.Second); ; {
		now, ok := broker.Lookup(info.ID)
		if ok && len(now.Clients) == 0 {
			break
		}
		if time.Now().After(until) {
			t.Fatal("viewer after re-source did not detach")
		}
		time.Sleep(25 * time.Millisecond)
	}
	waitSocketState(t, sock, true)
	assertStderrAlive("STDERR_AFTER_RESOURCE_DETACH")

	// Clean shell exit removes socket.
	_, err = f.WriteString("exit\r")
	must(err)
	must(cmd.Wait())
	waitSocketState(t, sock, false)
}

// TestRexSplitZshManagedPopup exercises real zsh + integrations/zsh/ax.zsh
// inside an isolated Rex 1.0.1 server with the stock rex.lua Ctrl-s a binding:
// unsplit (with floating overlay), split handoff (second & first split,
// overriding reuse elsewhere), repeat, detach returns shell, draft protection,
// cancellation, stale run rejection, inline ax pick, and nested tmux provenance.
func TestRexSplitZshManagedPopup(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_REX_VIEWERS=1 and AX_TEST_BINARY")
	}
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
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
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(ax, filepath.Join(binDir, "ax")))
	if tmuxBin, err := exec.LookPath("tmux"); err == nil {
		must(os.Symlink(tmuxBin, filepath.Join(binDir, "tmux")))
	}
	writeZshRC(t, root)
	t.Setenv("ZDOTDIR", root)
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte("offline=true\nauto_stores=false\nmuxes=['rex','tmux']\ndefault_location='all'\n"), 0600))
	lua, err := os.ReadFile("../muxkeys/rex.lua")
	must(err)
	init := fmt.Appendf(nil, "local config={command=%q,keys={[\"ctrl+s>a\"]={action=\"ax_pick\"}}}\n", ax)
	must(os.WriteFile(filepath.Join(root, "init.lua"), append(init, lua...), 0600))
	must(r.call("server.config_reload", nil, nil))

	info := managedFixture(t, root)
	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })
	loc := Location{Instance: r.generation, SessionID: source.ID, WindowID: source.Initial[0].ID}

	var last string
	wait := func(label string, fn func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); !fn(); {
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
	sendText := func(block, s string) {
		t.Helper()
		must(r.run(t.Context(), nil, nil, "send", "-b", block, "--", s))
	}
	blockProc := func(block string) (int, int) {
		t.Helper()
		var p struct {
			Child, Foreground rexProcess
			LastExit          any `json:"last_exit"`
		}
		if err := r.call("com.superlogical.terminal.process", map[string]string{"session_id": source.ID, "block_id": block}, &p); err != nil || p.LastExit != nil {
			return 0, 0
		}
		return p.Child.PID, p.Foreground.PID
	}
	waitZshArmed := func(block string) int {
		t.Helper()
		var fg int
		wait("zsh armed in "+block, func() bool {
			_, fg = blockProc(block)
			if fg <= 1 {
				return false
			}
			_, err := os.Lstat(filepath.Join(handoffDir, strconv.Itoa(fg)+".sock"))
			return err == nil
		})
		return fg
	}
	zshOpts := func() map[string]any {
		return map[string]any{
			"shell": "none", "login": false, "cwd": root,
			"command": []string{zshBin, "-i"},
			"env": map[string]string{
				"HOME": root, "ZDOTDIR": root, "XDG_STATE_HOME": root, "XDG_CONFIG_HOME": root,
				"AX_CONFIG": os.Getenv("AX_CONFIG"), "PATH": binDir + ":" + filepath.Dir(rex) + ":/usr/bin:/bin",
				"TERM": "xterm-256color", "REX_SERVER": r.endpoint,
			},
		}
	}
	openPopup := func(from string) (string, Location, func()) {
		t.Helper()
		must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": from}, nil))
		v, _, err := r.placeView(loc)
		must(err)
		winLoc := loc
		winLoc.WindowID = v.Active
		const launch = `assert(rex.call("client.key",{session_id=rex.session_id,block_id=rex.block_id,prefix={"ctrl+s"},
key={key="key_a",mods="",consumed_mods="",text="a",unshifted_codepoint=97,composing=false,action="press"}}).handled)
rex.sleep(15)`
		client := exec.Command(rex, "--server", r.endpoint, "--autostart=false", "do", "-s", source.ID, "-b", from, "-e", launch)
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
		return popup, winLoc, stop
	}

	// 1a. Unsplit zsh window with 0 existing viewers must NOT hand off in-place;
	// it must open a fresh tab outside the unsplit shell.
	var unsplitWin rexCreatedWindow
	must(r.call("session.new_window", map[string]any{
		"session_id": source.ID, "focus": true,
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": zshOpts()}},
	}, &unsplitWin))
	unsplitBlock := unsplitWin.Blocks[0]
	screen(unsplitBlock, "ZSH_READY>")
	unsplitFg := waitZshArmed(unsplitBlock)
	var overlay rexCreatedWindow
	must(r.call("session.new_layer", map[string]any{
		"session_id": source.ID, "window_id": unsplitWin.ID, "focus": false,
		"bounds": []float64{0.6, 0.6, 0.3, 0.3},
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell",
			"options": map[string]any{"shell": "none", "command": []string{"/bin/cat"}}}},
	}, &overlay))
	popup, winLoc, stop := openPopup(unsplitBlock)
	key(popup, "enter")
	wait("unsplit 0-client popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	v0, _, err := r.placeView(loc)
	must(err)
	if v0.Active == unsplitWin.ID {
		t.Fatalf("unsplit 0-client zsh unexpectedly landed in-place in %s", unsplitWin.ID)
	}
	if _, fg := blockProc(unsplitBlock); fg != unsplitFg {
		t.Fatalf("unsplit 0-client touched unsplit zsh shell: fg=%d want=%d", fg, unsplitFg)
	}
	existingTabID := v0.Active
	existingLoc := loc
	existingLoc.WindowID = existingTabID
	_, existingWin, err := r.placeView(existingLoc)
	must(err)
	existingBlock := existingWin.Focused
	screen(existingBlock, "POPUP-READY")
	sendText(existingBlock, "other-draft")
	screen(existingBlock, "other-draft")
	existingClient := func() int {
		now, ok := broker.Lookup(info.ID)
		if !ok || len(now.Clients) != 1 {
			t.Fatalf("expected 1 existing viewer, got %+v", now)
		}
		return now.Clients[0]
	}()

	// 1b. Unsplit zsh window (+ floating overlay) with an existing viewer must
	// keep verified same-container reuse of existingTabID.
	popup, winLoc, stop = openPopup(unsplitBlock)
	key(popup, "enter")
	wait("unsplit reuse popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	v, _, err := r.placeView(loc)
	must(err)
	if v.Active != existingTabID {
		t.Fatalf("unsplit zsh did not reuse existingTab %s; active=%s", existingTabID, v.Active)
	}
	if now, ok := broker.Lookup(info.ID); !ok || !slices.Equal(now.Clients, []int{existingClient}) {
		t.Fatalf("unsplit reuse changed clients: %+v", now)
	}

	// 2. Create a split window [splitA, splitB] of real zsh shells sourcing ax.zsh.
	var splitWin rexCreatedWindow
	must(r.call("session.new_window", map[string]any{
		"session_id": source.ID, "focus": true,
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": zshOpts()}},
	}, &splitWin))
	splitA := splitWin.Blocks[0]
	screen(splitA, "ZSH_READY>")
	waitZshArmed(splitA)
	var splitBRes rexCreatedWindow
	must(r.call("session.new_split", map[string]any{
		"session_id": source.ID, "anchor_id": splitA, "direction": "horizontal", "side": "after", "focus": true,
		"layout": map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": zshOpts()}},
	}, &splitBRes))
	splitB := splitBRes.Blocks[0]
	screen(splitB, "ZSH_READY>")
	splitBFg := waitZshArmed(splitB)
	vBefore, _, err := r.placeView(loc)
	must(err)
	winCount := len(vBefore.Windows)

	// 2a. Already open elsewhere: popup Enter, popup E with pretyped draft, and
	// direct inline `ax pick` from fresh splitB MUST focus existingTabID with
	// 0 new viewers and leave splitB's shell + draft untouched.
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "enter")
	wait("already-open splitB popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, _, err := r.placeView(loc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != existingTabID {
		t.Fatalf("already-open popup from splitB did not reuse existingTab %s: view=%+v", existingTabID, vAfter)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("already-open popup from splitB changed clients: %+v", cur)
	}
	if _, fg := blockProc(splitB); fg != splitBFg {
		t.Fatalf("already-open popup from splitB touched splitB shell: fg=%d want=%d", fg, splitBFg)
	}

	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitB}, nil))
	sendText(splitB, "echo KEEP_REX_DRAFT")
	screen(splitB, "echo KEEP_REX_DRAFT")
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "shift+e")
	wait("already-open draft popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, _, err = r.placeView(loc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != existingTabID {
		t.Fatalf("already-open draft popup did not reuse existingTab %s: active=%s", existingTabID, vAfter.Active)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("already-open draft popup duplicated viewer: %+v", cur)
	}
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitB}, nil))
	key(splitB, "enter")
	screen(splitB, "KEEP_REX_DRAFT")
	waitZshArmed(splitB)

	sendText(splitB, "ax pick")
	key(splitB, "enter")
	screen(splitB, "fixture")
	key(splitB, "enter")
	wait("direct splitB already-open reuse", func() bool {
		v, _, err := r.placeView(loc)
		return err == nil && v.Active == existingTabID
	})
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("direct splitB already-open reuse duplicated viewer: %+v", cur)
	}
	if waitZshArmed(splitB) != splitBFg {
		t.Fatal("direct splitB already-open reuse did not return splitB zsh")
	}

	// Detach existingBlock so the session is unopened (0 viewers) before testing
	// first-open placement into the calling split + repeat reuse.
	key(existingBlock, "ctrl+]")
	wait("existing Rex viewer detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	wait("existing Rex tab closed", func() bool {
		v, _, err := r.placeView(loc)
		return err == nil && len(v.Windows) == winCount-1
	})
	vBefore, _, err = r.placeView(loc)
	must(err)
	winCount = len(vBefore.Windows)

	// 2b. Unopened in second split (Enter): lands in exact splitB, no new tab!
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "enter")
	wait("splitB popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		if msg := capture(popup); strings.Contains(msg, "not confirmed") || strings.Contains(msg, "cannot verify") || strings.Contains(msg, "rejected") {
			t.Fatal(msg)
		}
		return !w.contains(popup)
	})
	stop()
	splitLoc := loc
	splitLoc.WindowID = splitWin.ID
	vAfter, wAfter, err := r.placeView(splitLoc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != splitWin.ID || wAfter.Focused != splitB || len(wAfter.Layers) != 1 || len(wAfter.Layers[0].Blocks) != 2 {
		t.Fatalf("did not land in exact splitB %s: view=%+v win=%+v", splitB, vAfter, wAfter)
	}
	screen(splitB, "POPUP-READY")
	screen(splitB, "other-draft")
	now, ok := broker.Lookup(info.ID)
	if !ok || !sameViewerRun(info, now) || len(broker.List()) != 1 || len(now.Clients) != 1 {
		t.Fatalf("unexpected broker state after splitB handoff: %+v", now)
	}
	_, viewerPID := blockProc(splitB)
	if viewerPID == splitBFg || !slices.Equal(now.Clients, []int{viewerPID}) {
		t.Fatalf("splitB foreground %d not sole client %v", viewerPID, now.Clients)
	}
	checkSplitProvenance(t, info, viewerPID, "rex:", "/pane:"+splitB)

	// 2c. Repeat while active in splitB (E), from idle sibling splitA (popup +
	// direct), and from unsplitBlock MUST all focus splitB with 1 viewer!
	sendText(splitB, "-in-split")
	screen(splitB, "other-draft-in-split")
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "shift+e")
	wait("active splitB repeat exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	now2, _ := broker.Lookup(info.ID)
	if len(vAfter.Windows) != winCount || vAfter.Active != splitWin.ID || wAfter.Focused != splitB || !slices.Equal(now2.Clients, []int{viewerPID}) {
		t.Fatalf("active repeat changed layout or clients: view=%+v clients=%v", vAfter, now2.Clients)
	}

	popup, winLoc, stop = openPopup(splitA)
	key(popup, "enter")
	wait("sibling splitA popup reuse exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != splitWin.ID || wAfter.Focused != splitB {
		t.Fatalf("sibling splitA popup did not focus splitB: view=%+v win=%+v", vAfter, wAfter)
	}
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{viewerPID}) {
		t.Fatalf("sibling splitA popup duplicated viewer: %+v", cur)
	}

	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitA}, nil))
	sendText(splitA, "ax pick")
	key(splitA, "enter")
	screen(splitA, "fixture")
	key(splitA, "enter")
	wait("sibling splitA direct reuse", func() bool {
		_, w, err := r.placeView(splitLoc)
		return err == nil && w.Focused == splitB
	})
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{viewerPID}) {
		t.Fatalf("sibling splitA direct duplicated viewer: %+v", cur)
	}
	waitZshArmed(splitA)

	popup, winLoc, stop = openPopup(unsplitBlock)
	key(popup, "enter")
	wait("unsplit repeat reuse exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != splitWin.ID || wAfter.Focused != splitB {
		t.Fatalf("unsplit repeat did not focus splitB: view=%+v win=%+v", vAfter, wAfter)
	}

	// 2d. Detach returns underlying zsh shell in splitB!
	key(splitB, "ctrl+]")
	wait("splitB detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	if waitZshArmed(splitB) != splitBFg {
		t.Fatal("detach did not return the exact original zsh shell in splitB")
	}
	sendText(splitB, "echo REX_SHELL_BACK")
	key(splitB, "enter")
	screen(splitB, "REX_SHELL_BACK")
	waitZshArmed(splitB)

	// 2e. Repeat after detach (E) in splitB lands in splitB again, then detach.
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "shift+e")
	wait("repeat after detach exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != splitWin.ID || wAfter.Focused != splitB {
		t.Fatalf("repeat after detach missed splitB: view=%+v win=%+v", vAfter, wAfter)
	}
	screen(splitB, "other-draft-in-split")
	key(splitB, "ctrl+]")
	wait("splitB detached again", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB)

	// 2f. First split (splitA, NOT last block!) lands focused on splitA!
	popup, winLoc, stop = openPopup(splitA)
	key(popup, "enter")
	wait("splitA popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if len(vAfter.Windows) != winCount || vAfter.Active != splitWin.ID || wAfter.Focused != splitA {
		t.Fatalf("first splitA handoff lost focus to %s: view=%+v win=%+v", wAfter.Focused, vAfter, wAfter)
	}
	screen(splitA, "other-draft-in-split")
	key(splitA, "ctrl+]")
	wait("splitA detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitA)

	// 3. Pretyped draft in splitB while unopened is protected untouched and falls
	// back safely to a new tab in the calling Rex session.
	sendText(splitB, "echo KEEP_REX_UNOPENED_DRAFT")
	screen(splitB, "echo KEEP_REX_UNOPENED_DRAFT")
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "enter")
	wait("draft popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, _, err = r.placeView(loc)
	must(err)
	if len(vAfter.Windows) != winCount+1 || vAfter.Active == splitWin.ID {
		t.Fatalf("unopened draft fallback did not open new tab: view=%+v", vAfter)
	}
	fbLoc := loc
	fbLoc.WindowID = vAfter.Active
	_, fbWin, err := r.placeView(fbLoc)
	must(err)
	screen(fbWin.Focused, "other-draft-in-split")
	key(fbWin.Focused, "ctrl+]")
	wait("draft fallback tab closed", func() bool {
		cur, ok := broker.Lookup(info.ID)
		v, _, err := r.placeView(loc)
		return ok && len(cur.Clients) == 0 && err == nil && len(v.Windows) == winCount
	})
	must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitB}, nil))
	key(splitB, "enter")
	screen(splitB, "KEEP_REX_UNOPENED_DRAFT")
	waitZshArmed(splitB)

	// 4. Cancellation (q) leaves splitB clean and ready for subsequent handoff.
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "q")
	wait("cancel popup exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if vAfter.Active != splitWin.ID || wAfter.Focused != splitB {
		t.Fatalf("cancel did not return focus to splitB: %+v", wAfter)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || len(cur.Clients) != 0 {
		t.Fatalf("cancel attached viewer: %+v", cur)
	}
	waitZshArmed(splitB)
	sendText(splitB, "print -u2 REX_STDERR_AFTER_CANCEL")
	key(splitB, "enter")
	wait("rex stderr after cancel", func() bool {
		return strings.Count(capture(splitB), "REX_STDERR_AFTER_CANCEL") >= 2
	})
	waitZshArmed(splitB)

	// Confirm splitB still hands off cleanly after cancellation.
	popup, winLoc, stop = openPopup(splitB)
	key(popup, "enter")
	wait("post-cancel splitB exit", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if vAfter.Active != splitWin.ID || wAfter.Focused != splitB || len(vAfter.Windows) != winCount {
		t.Fatalf("post-cancel handoff missed splitB: view=%+v win=%+v", vAfter, wAfter)
	}
	key(splitB, "ctrl+]")
	wait("post-cancel splitB detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB)

	// 5. Direct inline `ax pick` inside splitB when unopened stays inline and is
	// then reused by a repeat selection from unsplitBlock.
	sendText(splitB, "ax pick")
	key(splitB, "enter")
	screen(splitB, "fixture")
	key(splitB, "enter")
	wait("inline splitB attached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 1
	})
	inlineClient := func() int { cur, _ := broker.Lookup(info.ID); return cur.Clients[0] }()
	popup, winLoc, stop = openPopup(unsplitBlock)
	key(popup, "enter")
	wait("unsplit reuse of inline splitB", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	vAfter, wAfter, err = r.placeView(splitLoc)
	must(err)
	if vAfter.Active != splitWin.ID || wAfter.Focused != splitB || len(vAfter.Windows) != winCount {
		t.Fatalf("unsplit popup did not reuse inline splitB: view=%+v win=%+v", vAfter, wAfter)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{inlineClient}) {
		t.Fatalf("unsplit reuse of inline splitB duplicated viewer: %+v", cur)
	}
	key(splitB, "ctrl+]")
	wait("inline splitB detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB)

	// 5b. Nested tmux client running inside splitA while unopened: outer Rex sees
	// tmux as busy and opens a new tab instead of hijacking nested tmux's zsh.
	if tmuxBin, err := exec.LookPath("tmux"); err == nil {
		nestedSock := filepath.Join(root, "nested-rex-tmux.sock")
		t.Cleanup(func() { _ = exec.Command(tmuxBin, "-S", nestedSock, "kill-server").Run() })
		must(r.call("session.focus_block", map[string]string{"session_id": source.ID, "block_id": splitA}, nil))
		sendText(splitA, fmt.Sprintf("tmux -S %s -f /dev/null new-session %s", quoteShellArgv([]string{nestedSock}), quoteShellArgv([]string{zshBin + " -i"})))
		key(splitA, "enter")
		wait("nested tmux running in splitA", func() bool {
			out, err := exec.Command(tmuxBin, "-S", nestedSock, "list-panes", "-a", "-F", "#{pane_pid}").Output()
			if err != nil {
				return false
			}
			p := strings.TrimSpace(string(out))
			if p == "" {
				return false
			}
			_, err = os.Lstat(filepath.Join(handoffDir, p+".sock"))
			return err == nil
		})
		popup, winLoc, stop = openPopup(splitA)
		key(popup, "enter")
		wait("outer Rex popup over nested tmux exit", func() bool {
			_, w, err := r.placeView(winLoc)
			must(err)
			return !w.contains(popup)
		})
		stop()
		vAfter, _, err = r.placeView(loc)
		must(err)
		if len(vAfter.Windows) != winCount+1 || vAfter.Active == splitWin.ID {
			t.Fatalf("outer Rex over nested tmux did not open new tab: view=%+v", vAfter)
		}
		nestedLoc := loc
		nestedLoc.WindowID = vAfter.Active
		_, nw, err := r.placeView(nestedLoc)
		must(err)
		screen(nw.Focused, "other-draft-in-split")
		key(nw.Focused, "ctrl+]")
		wait("nested fallback tab closed", func() bool {
			cur, ok := broker.Lookup(info.ID)
			v, _, err := r.placeView(loc)
			return ok && len(cur.Clients) == 0 && err == nil && len(v.Windows) == winCount
		})
		_ = exec.Command(tmuxBin, "-S", nestedSock, "kill-server").Run()
		waitZshArmed(splitA)
	}

	// 6. Stale run fails closed: no handoff, no new tab, splitB stays at prompt.
	popup, winLoc, stop = openPopup(splitB)
	must(broker.Stop(t.Context(), info.ID, info.RunID))
	info = managedFixture(t, root)
	key(popup, "enter")
	screen(popup, "changed")
	if cur, ok := broker.Lookup(info.ID); !ok || len(cur.Clients) != 0 {
		t.Fatalf("stale run attached a client: %+v", cur)
	}
	vAfter, _, err = r.placeView(loc)
	must(err)
	if len(vAfter.Windows) > winCount {
		t.Fatalf("stale run opened a new window: %d -> %d", winCount, len(vAfter.Windows))
	}
	key(popup, "q")
	wait("stale popup dismissed", func() bool {
		_, w, err := r.placeView(winLoc)
		must(err)
		return !w.contains(popup)
	})
	stop()
	waitZshArmed(splitB)
}

// TestTernSplitZshManagedPopup exercises real zsh + integrations/zsh/ax.zsh
// inside an isolated Tern daemon: unsplit (with PIP overlay), split handoff
// (second & first split, overriding reuse elsewhere), repeat, detach returns
// shell, draft protection, cancellation, inline ax pick, and stale rejection.
func TestTernSplitZshManagedPopup(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TERN_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TERN_VIEWERS=1 and AX_TEST_BINARY")
	}
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	exe, err := exec.LookPath("tern")
	must(err)
	clearMuxHost(t)
	root, err := os.MkdirTemp("/tmp", "ax-tern-split-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	socket := filepath.Join(root, "daemon.sock")
	cfgPath := filepath.Join(root, "ax.toml")
	binDir := filepath.Join(root, "bin")
	must(os.Mkdir(binDir, 0700))
	must(os.Symlink(ax, filepath.Join(binDir, "ax")))
	writeZshRC(t, root)
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TMUX_TMPDIR", "TMPDIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("ZDOTDIR", root)
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("TERN_CONFIG_DIR", filepath.Join(root, "tern"))
	t.Setenv("TERN_DAEMON_SOCKET", socket)
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	must(os.WriteFile(cfgPath, []byte("offline=true\nauto_stores=false\nmux='tern'\ndefault_location='all'\nmux_binding_history=false\n"), 0600))
	info := managedFixture(t, root)
	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })

	server := exec.Command(exe, "daemon", "--socket", socket)
	server.Dir = root
	server.Env = []string{
		"HOME=" + root, "ZDOTDIR=" + root, "PATH=" + binDir + ":/usr/bin:/bin", "SHELL=" + zshBin,
		"TMPDIR=" + root, "TERN_DAEMON_SOCKET=" + socket, "TERN_CONFIG_DIR=" + os.Getenv("TERN_CONFIG_DIR"),
		"XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root, "AX_CONFIG=" + cfgPath,
	}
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
		for until := time.Now().Add(8 * time.Second); !ready(); {
			if time.Now().After(until) {
				t.Fatalf("timeout: %s\n%s", label, last)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	wait("private daemon", func() bool { _, err := tm.instance(); return err == nil })
	action := func(verb string, args ...string) ternResult {
		t.Helper()
		r, err := tm.action(verb, args...)
		must(err)
		return r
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
	waitZshArmed := func(block uint64) int {
		t.Helper()
		var fg int
		wait("tern zsh armed", func() bool {
			p := tm.managedProcess(block)
			fg = p.Foreground.PID
			if fg <= 1 || p.Group != fg {
				return false
			}
			_, err := os.Lstat(filepath.Join(handoffDir, strconv.Itoa(fg)+".sock"))
			return err == nil
		})
		return fg
	}
	cmdEnv := func(marker string, args ...string) []string {
		base := []string{
			"--cwd", root, "--", "/usr/bin/env",
			"HOME=" + root, "ZDOTDIR=" + root, "AX_CONFIG=" + cfgPath,
			"XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root,
			"AX_ORIGIN_TERN_PANE=" + marker, "PATH=" + binDir + ":/usr/bin:/bin", "TERN_EXE=" + exe,
		}
		return append(base, args...)
	}

	// Start with an unsplit zsh tab + a second tab running an existing viewer.
	unsplit := action("new", append([]string{"session", "Work"}, cmdEnv("", zshBin, "-i")...)...)
	screen(unsplit.Block, "ZSH_READY>")
	waitZshArmed(unsplit.Block)
	existing := action("new", append([]string{"tab", ternID(unsplit.Session)}, cmdEnv("", ax, "attach", info.ID)...)...)
	action("focus", ternID(existing.Block))
	screen(existing.Block, "POPUP-READY")
	action("send", ternID(existing.Block), "text", "tern-other-draft")
	screen(existing.Block, "tern-other-draft")
	existingClient := tm.managedPID(existing.Block)

	tabsCount := func() int {
		s := snapshot()
		parent, _, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(unsplit.Session)})
		must(err)
		return len(parent.Tabs)
	}
	openPopup := func(from ternResult) ternResult {
		t.Helper()
		origin := ternID(from.Block)
		action("focus", origin)
		popup := action("split", append([]string{origin, "right"}, cmdEnv(origin, ax, "pick")...)...)
		action("pip", ternID(popup.Block), "--over", origin, "--corner", "tr")
		action("focus", ternID(popup.Block))
		screen(popup.Block, "fixture")
		return popup
	}
	waitPopupExit := func(from, popup ternResult) {
		t.Helper()
		wait("tern popup exit", func() bool {
			s := snapshot()
			if !s.ids[popup.Block] {
				return true
			}
			_, cur, err := s.lookup(Location{Instance: s.instance, SessionID: ternID(unsplit.Session), WindowID: ternID(from.Tab)})
			must(err)
			for _, b := range cur.Blocks {
				if b.ID == popup.Block && b.Exited != nil {
					if *b.Exited != 0 || tm.managedPID(b.ID) != 0 {
						t.Fatalf("picker failed: %+v", b)
					}
					return true
				}
			}
			raw, _ := tm.output(t.Context(), "capture", ternID(popup.Block))
			last = string(raw)
			return false
		})
		if snapshot().ids[popup.Block] {
			action("close", ternID(popup.Block))
		}
	}

	// 1. Unsplit zsh tab + floating PIP overlay must NOT hand off in-place;
	// it must keep same-container reuse of existing tab.
	overlay := action("split", append([]string{ternID(unsplit.Block), "right"}, cmdEnv("", "/bin/cat")...)...)
	action("pip", ternID(overlay.Block), "--over", ternID(unsplit.Block), "--corner", "bl")
	popup := openPopup(unsplit)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(unsplit, popup)
	if dst, _ := snapshot().shownBlock(); dst != existing {
		t.Fatalf("unsplit Tern zsh did not reuse existing tab: got %+v, want %+v", dst, existing)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("unsplit reuse changed clients: %+v", cur)
	}

	// 2. Fresh split tab [splitA, splitB] of real zsh shells.
	splitA := action("new", append([]string{"tab", ternID(unsplit.Session)}, cmdEnv("", zshBin, "-i")...)...)
	screen(splitA.Block, "ZSH_READY>")
	waitZshArmed(splitA.Block)
	splitB := action("split", append([]string{ternID(splitA.Block), "right"}, cmdEnv("", zshBin, "-i")...)...)
	screen(splitB.Block, "ZSH_READY>")
	splitBFg := waitZshArmed(splitB.Block)
	baseTabs := tabsCount()

	// 2a. Already open elsewhere: popup Enter, popup E with pretyped draft, and
	// direct inline `ax pick` from fresh splitB MUST focus existing with 0 new
	// viewers and leave splitB's shell + draft untouched.
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != existing || tabsCount() != baseTabs {
		t.Fatalf("already-open popup from splitB did not reuse existing: got %+v want %+v tabs=%d/%d", dst, existing, tabsCount(), baseTabs)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("already-open popup from splitB duplicated viewer: %+v", cur)
	}
	if fg := tm.managedProcess(splitB.Block).Foreground.PID; fg != splitBFg {
		t.Fatalf("already-open popup from splitB touched splitB shell: fg=%d want=%d", fg, splitBFg)
	}

	action("focus", ternID(splitB.Block))
	action("send", ternID(splitB.Block), "text", "echo KEEP_TERN_DRAFT")
	screen(splitB.Block, "echo KEEP_TERN_DRAFT")
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "shift+e")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != existing || tabsCount() != baseTabs {
		t.Fatalf("already-open draft popup did not reuse existing: %+v", dst)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("already-open draft popup duplicated viewer: %+v", cur)
	}
	action("focus", ternID(splitB.Block))
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "KEEP_TERN_DRAFT")
	waitZshArmed(splitB.Block)

	action("send", ternID(splitB.Block), "text", "ax pick")
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "fixture")
	action("send", ternID(splitB.Block), "keys", "enter")
	wait("direct splitB already-open reuse", func() bool {
		dst, _ := snapshot().shownBlock()
		return dst == existing
	})
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("direct splitB already-open reuse duplicated viewer: %+v", cur)
	}
	if waitZshArmed(splitB.Block) != splitBFg {
		t.Fatal("direct splitB already-open reuse did not return splitB zsh")
	}

	// Detach and close existing tab so the session is unopened (0 viewers) before
	// testing first-open placement into the calling split + repeat reuse.
	action("send", ternID(existing.Block), "keys", "ctrl+]")
	wait("existing Tern viewer detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	action("close", ternID(existing.Block))
	baseTabs = tabsCount()

	// 2b. Unopened in splitB (Enter): lands inside exact splitB, no new tab!
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("did not land in exact splitB: shown=%+v want=%+v tabs=%d/%d", dst, splitB, tabsCount(), baseTabs)
	}
	screen(splitB.Block, "tern-other-draft")
	viewerPID := tm.managedProcess(splitB.Block).Foreground.PID
	now, ok := broker.Lookup(info.ID)
	if !ok || !sameViewerRun(info, now) || !slices.Equal(now.Clients, []int{viewerPID}) {
		t.Fatalf("unexpected Tern splitB clients: %+v (fg=%d)", now, viewerPID)
	}
	checkSplitProvenance(t, info, viewerPID, "tern:", "/pane:"+ternID(splitB.Block))

	// 2c. Repeat while active in splitB (E), from idle sibling splitA (popup +
	// direct), and from unsplit MUST all focus splitB with 1 viewer!
	action("send", ternID(splitB.Block), "text", "-split")
	screen(splitB.Block, "tern-other-draft-split")
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "shift+e")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("active repeat changed target: %+v", dst)
	}
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{viewerPID}) {
		t.Fatalf("active repeat duplicated viewer: %+v", cur)
	}

	popup = openPopup(splitA)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(splitA, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("sibling splitA popup did not focus splitB: %+v", dst)
	}
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{viewerPID}) {
		t.Fatalf("sibling splitA popup duplicated viewer: %+v", cur)
	}

	action("focus", ternID(splitA.Block))
	action("send", ternID(splitA.Block), "text", "ax pick")
	action("send", ternID(splitA.Block), "keys", "enter")
	screen(splitA.Block, "fixture")
	action("send", ternID(splitA.Block), "keys", "enter")
	wait("sibling splitA direct reuse", func() bool {
		dst, _ := snapshot().shownBlock()
		return dst == splitB
	})
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{viewerPID}) {
		t.Fatalf("sibling splitA direct duplicated viewer: %+v", cur)
	}
	waitZshArmed(splitA.Block)

	popup = openPopup(unsplit)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(unsplit, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("unsplit repeat did not focus splitB: %+v", dst)
	}

	// 2d. Detach returns underlying zsh shell in splitB.
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	wait("tern splitB detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	if waitZshArmed(splitB.Block) != splitBFg {
		t.Fatal("detach did not return original zsh in Tern splitB")
	}
	action("send", ternID(splitB.Block), "text", "echo TERN_SHELL_BACK")
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "TERN_SHELL_BACK")
	waitZshArmed(splitB.Block)

	// 2e. Repeat after detach (E) in splitB, then detach, then first split splitA (Enter).
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "shift+e")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("repeat after detach missed splitB: %+v", dst)
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	wait("tern splitB detached 2", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB.Block)

	popup = openPopup(splitA)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(splitA, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitA || tabsCount() != baseTabs {
		t.Fatalf("first splitA handoff missed splitA: %+v", dst)
	}
	action("send", ternID(splitA.Block), "keys", "ctrl+]")
	wait("tern splitA detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitA.Block)

	// 3. Pretyped draft in splitB while unopened is protected untouched and falls
	// back safely to a new tab in the calling Tern session.
	action("send", ternID(splitB.Block), "text", "echo KEEP_TERN_UNOPENED_DRAFT")
	screen(splitB.Block, "echo KEEP_TERN_UNOPENED_DRAFT")
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(splitB, popup)
	fb, _ := snapshot().shownBlock()
	if fb.Session != unsplit.Session || fb.Tab == splitB.Tab || tabsCount() != baseTabs+1 {
		t.Fatalf("unopened draft fallback did not open new tab: shown=%+v tabs=%d/%d", fb, tabsCount(), baseTabs+1)
	}
	screen(fb.Block, "tern-other-draft-split")
	action("send", ternID(fb.Block), "keys", "ctrl+]")
	wait("tern draft fallback detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	action("close", ternID(fb.Block))
	action("focus", ternID(splitB.Block))
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "KEEP_TERN_UNOPENED_DRAFT")
	waitZshArmed(splitB.Block)

	// 4. Cancellation (q) leaves splitB clean and ready.
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "q")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB {
		t.Fatalf("cancel did not return to splitB: %+v", dst)
	}
	waitZshArmed(splitB.Block)
	action("send", ternID(splitB.Block), "text", "print -u2 TERN_STDERR_AFTER_CANCEL")
	action("send", ternID(splitB.Block), "keys", "enter")
	wait("tern stderr after cancel", func() bool {
		raw, err := tm.output(t.Context(), "capture", ternID(splitB.Block))
		must(err)
		last = string(raw)
		return strings.Count(last, "TERN_STDERR_AFTER_CANCEL") >= 2
	})
	waitZshArmed(splitB.Block)

	// Confirm splitB still hands off cleanly after cancellation.
	popup = openPopup(splitB)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(splitB, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("post-cancel handoff missed splitB: %+v", dst)
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	wait("tern post-cancel detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB.Block)

	// 5. Direct inline `ax pick` in splitB when unopened stays inline and is
	// then reused by a repeat selection from unsplit.
	action("send", ternID(splitB.Block), "text", "ax pick")
	action("send", ternID(splitB.Block), "keys", "enter")
	screen(splitB.Block, "fixture")
	action("send", ternID(splitB.Block), "keys", "enter")
	wait("tern inline attached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 1
	})
	inlineClient := func() int { cur, _ := broker.Lookup(info.ID); return cur.Clients[0] }()
	popup = openPopup(unsplit)
	action("send", ternID(popup.Block), "keys", "enter")
	waitPopupExit(unsplit, popup)
	if dst, _ := snapshot().shownBlock(); dst != splitB || tabsCount() != baseTabs {
		t.Fatalf("unsplit popup did not reuse inline splitB: %+v", dst)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{inlineClient}) {
		t.Fatalf("unsplit reuse of inline splitB duplicated viewer: %+v", cur)
	}
	action("send", ternID(splitB.Block), "keys", "ctrl+]")
	wait("tern inline detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB.Block)

	// 6. Stale run fails closed without handoff or new tab.
	popup = openPopup(splitB)
	must(broker.Stop(t.Context(), info.ID, info.RunID))
	info = managedFixture(t, root)
	action("send", ternID(popup.Block), "keys", "enter")
	screen(popup.Block, "changed")
	if cur, ok := broker.Lookup(info.ID); !ok || len(cur.Clients) != 0 || tabsCount() > baseTabs {
		t.Fatalf("stale run attached or created tab: %+v tabs=%d", cur, tabsCount())
	}
	action("send", ternID(popup.Block), "keys", "q")
	waitPopupExit(splitB, popup)
	waitZshArmed(splitB.Block)
}

// TestTmuxSplitZshManagedPopup exercises real zsh + integrations/zsh/ax.zsh
// inside an isolated tmux 3.8 server (with outer Rex env vars inherited to
// verify nested-client provenance): unsplit, split handoff overriding reuse,
// repeat, detach returns shell, draft protection, cancellation, inline ax pick,
// and stale run rejection.
func TestTmuxSplitZshManagedPopup(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TMUX") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TMUX=1 and AX_TEST_BINARY")
	}
	zshBin, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("requires zsh")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	binary, err := exec.LookPath("tmux")
	must(err)
	root, err := os.MkdirTemp("/tmp", "ax-tmux-split-")
	must(err)
	t.Cleanup(func() { os.RemoveAll(root) })
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("ZDOTDIR", root)
	t.Setenv("AX_CONFIG", root+"/ax.toml")
	must(uistate.SavePicker(uistate.Prefs{GroupBy: "none", HideNonAgentPanes: true}))
	must(os.Mkdir(root+"/bin", 0700))
	must(os.Symlink(ax, root+"/bin/ax"))
	must(os.Symlink(binary, root+"/bin/tmux"))
	writeZshRC(t, root)
	must(os.WriteFile(root+"/ax.toml", []byte("offline=true\nauto_stores=false\nmux='tmux'\ndefault_location='all'\n"), 0600))
	info := managedFixture(t, root)
	handoffDir, err := SplitHandoffDir(true)
	must(err)
	t.Cleanup(func() { os.RemoveAll(handoffDir) })

	// Include outer Rex env vars to exercise nested-tmux server provenance.
	cmd := func(args ...string) *exec.Cmd {
		c := exec.Command(binary, append([]string{"-S", root + "/private", "-f", "/dev/null"}, args...)...)
		c.Dir = root
		c.Env = []string{
			"HOME=" + root, "ZDOTDIR=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root,
			"XDG_RUNTIME_DIR=" + root, "AX_CONFIG=" + root + "/ax.toml",
			"PATH=" + root + "/bin:/usr/bin:/bin", "SHELL=" + zshBin, "TERM=xterm-256color",
			"TERM_PROGRAM=rex", "REX_BLOCK=block:01234567-89ab-cdef-0123-456789abcde9",
			"REX_SERVER=unix://" + root + "/rex.sock", "TMUX_TMPDIR=" + root, "TMPDIR=" + root,
		}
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

	// Window 0: existing live viewer with a draft.
	tm("new-session", "-ds", "source", "-x", "150", "-y", "40", "exec ax attach fixture")
	tm("set", "-g", "prefix", "C-s")
	tm("set", "-g", "default-shell", zshBin)
	tm("set", "-g", "default-command", zshBin+" -i")

	attachCmd := cmd("attach", "-t", "source")
	terminal, err := pty.StartWithSize(attachCmd, &pty.Winsize{Cols: 150, Rows: 40})
	must(err)
	cap := &ptyCapture{}
	go func() { _, _ = io.Copy(cap, terminal) }()
	t.Cleanup(func() { terminal.Close(); _ = attachCmd.Process.Kill(); _ = attachCmd.Wait() })

	key := func(keys string) {
		t.Helper()
		_, err := terminal.WriteString(keys)
		must(err)
	}
	wait := func(label string, ready func() bool) {
		t.Helper()
		for until := time.Now().Add(8 * time.Second); !ready(); {
			if time.Now().After(until) {
				text := cap.String()
				t.Fatalf("timeout: %s; jobs=%q panes=%q\n%s", label, tm("show-messages", "-J"),
					tm("list-panes", "-s", "-t", "source", "-F", "#{window_id} #{pane_id} #{pane_pid}"),
					text[max(0, len(text)-2500):])
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	focused := func() []string {
		return strings.Fields(tm("list-clients", "-t", "source", "-F", "#{session_id} #{window_id} #{pane_id} #{pane_pid}"))
	}
	wait("attached client", func() bool { return len(focused()) == 4 })
	existingFocus := focused()
	existingWin, existingPane := existingFocus[1], existingFocus[2]
	wait("existing viewer ready", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 1 && strings.Contains(tm("capture-pane", "-pt", existingPane), "POPUP-READY")
	})
	existingClient := func() int { cur, _ := broker.Lookup(info.ID); return cur.Clients[0] }()
	key("tmux-other-draft")
	wait("existing draft", func() bool { return strings.Contains(tm("capture-pane", "-pt", existingPane), "tmux-other-draft") })

	waitZshArmed := func(pane string) int {
		t.Helper()
		var pid int
		wait("tmux zsh armed "+pane, func() bool {
			raw := tm("display-message", "-p", "-t", pane, "#{pane_pid}")
			p, err := strconv.Atoi(raw)
			if err != nil || p <= 1 {
				return false
			}
			pid = p
			_, err = os.Lstat(filepath.Join(handoffDir, strconv.Itoa(p)+".sock"))
			return err == nil
		})
		return pid
	}
	bindPopup := func(withOrigin bool) {
		launch, flag := "exec ax pick", "-E"
		if withOrigin {
			launch, flag = "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick", "-EE"
		}
		tm("bind", "a", "display-popup", flag, "-d", "#{pane_current_path}", "-h", "85%", "-w", "90%", launch)
	}
	openPopup := func(withOrigin bool) int {
		t.Helper()
		bindPopup(withOrigin)
		offset := len(cap.String())
		key("\x13a")
		wait("tmux popup open", func() bool {
			return strings.Contains(cap.String()[offset:], "fixture")
		})
		return offset
	}
	waitPopupClosed := func() {
		t.Helper()
		wait("tmux popup closed", func() bool {
			return !strings.Contains(tm("show-messages", "-J"), "ax pick")
		})
	}
	winCount := func() int {
		return len(strings.Split(tm("list-windows", "-t", "source", "-F", "#{window_id}"), "\n"))
	}

	// 1. Unsplit zsh window must NOT hand off in-place; it must reuse existingWin.
	unsplitInfo := strings.Fields(tm("new-window", "-t", "source:", "-P", "-F", "#{window_id} #{pane_id}", zshBin+" -i"))
	unsplitWin, unsplitPane := unsplitInfo[0], unsplitInfo[1]
	waitZshArmed(unsplitPane)
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != existingWin || got[2] != existingPane {
		t.Fatalf("unsplit tmux zsh did not reuse existing window: got %v want %s.%s", got, existingWin, existingPane)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("unsplit reuse changed clients: %+v", cur)
	}

	// 2. Freshly split window [splitA, splitB] of real zsh shells.
	splitInfo := strings.Fields(tm("new-window", "-t", "source:", "-P", "-F", "#{window_id} #{pane_id}", zshBin+" -i"))
	splitWin, splitA := splitInfo[0], splitInfo[1]
	waitZshArmed(splitA)
	splitB := tm("split-window", "-h", "-t", splitA, "-P", "-F", "#{pane_id}", zshBin+" -i")
	splitBPID := waitZshArmed(splitB)
	baseWins := winCount()
	geomBefore := tm("list-panes", "-t", "source:"+splitWin, "-F", "#{pane_id} #{pane_width}x#{pane_height}")

	// 2a. Already open elsewhere: popup Enter, popup E with pretyped draft, and
	// direct inline `ax pick` from fresh splitB MUST focus existingWin with 0 new
	// viewers and leave splitB's shell + draft untouched.
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != existingWin || got[2] != existingPane || winCount() != baseWins {
		t.Fatalf("already-open popup from splitB did not reuse existing: got=%v want=%s.%s wins=%d/%d", got, existingWin, existingPane, winCount(), baseWins)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("already-open popup from splitB duplicated viewer: %+v", cur)
	}

	tm("select-window", "-t", "source:"+splitWin)
	tm("select-pane", "-t", splitB)
	key("echo KEEP_TMUX_DRAFT")
	wait("draft typed", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "echo KEEP_TMUX_DRAFT") })
	openPopup(true)
	key("E")
	waitPopupClosed()
	if got := focused(); got[1] != existingWin || got[2] != existingPane || winCount() != baseWins {
		t.Fatalf("already-open draft popup did not reuse existing: %v", got)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("already-open draft popup duplicated viewer: %+v", cur)
	}
	tm("select-window", "-t", "source:"+splitWin)
	tm("select-pane", "-t", splitB)
	key("\r")
	wait("draft executed intact", func() bool {
		out := tm("capture-pane", "-pt", splitB)
		return strings.Count(out, "KEEP_TMUX_DRAFT") >= 2
	})
	waitZshArmed(splitB)

	key("ax pick\r")
	wait("direct splitB picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "fixture") })
	key("\r")
	wait("direct splitB already-open reuse", func() bool {
		got := focused()
		return len(got) == 4 && got[1] == existingWin && got[2] == existingPane
	})
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{existingClient}) {
		t.Fatalf("direct splitB already-open reuse duplicated viewer: %+v", cur)
	}
	if waitZshArmed(splitB) != splitBPID {
		t.Fatal("direct splitB already-open reuse did not return splitB zsh")
	}
	if geom := tm("list-panes", "-t", "source:"+splitWin, "-F", "#{pane_id} #{pane_width}x#{pane_height}"); geom != geomBefore {
		t.Fatalf("reuse changed the calling split geometry: %q -> %q", geomBefore, geom)
	}

	// Kill existingWin so the session is unopened (0 viewers) before testing
	// first-open placement into the calling split + repeat reuse.
	tm("kill-window", "-t", "source:"+existingWin)
	wait("existing tmux viewer gone", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	tm("select-window", "-t", "source:"+splitWin)
	tm("select-pane", "-t", splitB)
	baseWins = winCount()
	geomBefore = tm("list-panes", "-t", "source:"+splitWin, "-F", "#{pane_id} #{pane_width}x#{pane_height}")

	// 2b. Unopened in splitB (Enter): lands inside exact splitB, no new window!
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("did not land in exact tmux splitB: got=%v want=%s.%s wins=%d/%d", got, splitWin, splitB, winCount(), baseWins)
	}
	if geom := tm("list-panes", "-t", "source:"+splitWin, "-F", "#{pane_id} #{pane_width}x#{pane_height}"); geom != geomBefore {
		t.Fatalf("split geometry changed: %q -> %q", geomBefore, geom)
	}
	wait("tmux splitB draft visible", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "tmux-other-draft") })
	now, ok := broker.Lookup(info.ID)
	if !ok || !sameViewerRun(info, now) || len(now.Clients) != 1 {
		t.Fatalf("unexpected tmux splitB clients: %+v", now)
	}
	splitViewer := now.Clients[0]
	checkSplitProvenance(t, info, splitViewer, "tmux:", "/pane:"+splitB+"/window:"+splitWin)

	// 2c. Repeat while active in splitB (E), from idle sibling splitA (popup +
	// direct), and from unsplitPane MUST all focus splitB with 1 viewer!
	key("-split")
	wait("splitB draft update", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "tmux-other-draft-split") })
	openPopup(false)
	key("E")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("active repeat changed focus: %v", got)
	}
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{splitViewer}) {
		t.Fatalf("active repeat duplicated viewer: %+v", cur)
	}

	tm("select-pane", "-t", splitA)
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("sibling splitA popup did not focus splitB: %v", got)
	}
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{splitViewer}) {
		t.Fatalf("sibling splitA popup duplicated viewer: %+v", cur)
	}

	tm("select-pane", "-t", splitA)
	key("ax pick\r")
	wait("sibling splitA direct picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitA), "fixture") })
	key("\r")
	wait("sibling splitA direct reuse", func() bool {
		got := focused()
		return len(got) == 4 && got[1] == splitWin && got[2] == splitB
	})
	if cur, _ := broker.Lookup(info.ID); !slices.Equal(cur.Clients, []int{splitViewer}) {
		t.Fatalf("sibling splitA direct duplicated viewer: %+v", cur)
	}
	waitZshArmed(splitA)

	tm("select-window", "-t", "source:"+unsplitWin)
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("unsplit repeat did not focus splitB: %v", got)
	}

	// 2d. Detach returns underlying zsh shell in splitB!
	key("\x1d")
	wait("tmux splitB detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	if waitZshArmed(splitB) != splitBPID {
		t.Fatal("detach did not return original zsh in tmux splitB")
	}
	key("echo TMUX_SHELL_BACK\r")
	wait("tmux shell back", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "TMUX_SHELL_BACK") })
	waitZshArmed(splitB)

	// 2e. Repeat after detach (E) in splitB lands in splitB again, then detach.
	openPopup(true)
	key("E")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("repeat after detach missed splitB: %v", got)
	}
	key("\x1d")
	wait("tmux splitB detached 2", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB)

	// 3. Pretyped draft in splitB while unopened is protected untouched and falls
	// back safely to a new window in the calling tmux session.
	key("echo KEEP_TMUX_UNOPENED_DRAFT")
	wait("unopened draft typed", func() bool {
		return strings.Contains(tm("capture-pane", "-pt", splitB), "echo KEEP_TMUX_UNOPENED_DRAFT")
	})
	openPopup(true)
	key("\r")
	waitPopupClosed()
	fbWin := focused()[1]
	if fbWin == splitWin || winCount() != baseWins+1 {
		t.Fatalf("unopened draft fallback did not open new window: focused=%v wins=%d/%d", focused(), winCount(), baseWins+1)
	}
	tm("kill-window", "-t", "source:"+fbWin)
	wait("draft fallback detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	tm("select-window", "-t", "source:"+splitWin)
	tm("select-pane", "-t", splitB)
	key("\r")
	wait("unopened draft executed intact", func() bool {
		out := tm("capture-pane", "-pt", splitB)
		return strings.Count(out, "KEEP_TMUX_UNOPENED_DRAFT") >= 2
	})
	waitZshArmed(splitB)

	// 4. Cancellation (q) leaves splitB clean and ready.
	openPopup(true)
	key("q")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB {
		t.Fatalf("cancel moved focus: %v", got)
	}
	waitZshArmed(splitB)
	key("print -u2 TMUX_STDERR_AFTER_CANCEL\r")
	wait("tmux stderr after cancel", func() bool {
		return strings.Count(tm("capture-pane", "-pt", splitB), "TMUX_STDERR_AFTER_CANCEL") >= 2
	})
	waitZshArmed(splitB)

	// Confirm splitA (first split) also hands off cleanly after cancellation.
	tm("select-pane", "-t", splitA)
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitA || winCount() != baseWins {
		t.Fatalf("splitA handoff missed splitA: %v", got)
	}
	key("\x1d")
	wait("splitA detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitA)
	tm("select-pane", "-t", splitB)

	// 5. Direct inline `ax pick` in splitB when unopened stays inline and is then
	// reused by a repeat selection from unsplitPane.
	key("ax pick\r")
	wait("inline picker", func() bool { return strings.Contains(tm("capture-pane", "-pt", splitB), "fixture") })
	key("\r")
	wait("inline attached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 1
	})
	inlineClient := func() int { cur, _ := broker.Lookup(info.ID); return cur.Clients[0] }()
	tm("select-window", "-t", "source:"+unsplitWin)
	openPopup(true)
	key("\r")
	waitPopupClosed()
	if got := focused(); got[1] != splitWin || got[2] != splitB || winCount() != baseWins {
		t.Fatalf("unsplit popup did not reuse inline splitB: %v", got)
	}
	if cur, ok := broker.Lookup(info.ID); !ok || !slices.Equal(cur.Clients, []int{inlineClient}) {
		t.Fatalf("unsplit reuse of inline splitB duplicated viewer: %+v", cur)
	}
	key("\x1d")
	wait("inline detached", func() bool {
		cur, ok := broker.Lookup(info.ID)
		return ok && len(cur.Clients) == 0
	})
	waitZshArmed(splitB)

	// 6. Stale run fails closed without handoff or new window.
	offset := openPopup(true)
	must(broker.Stop(t.Context(), info.ID, info.RunID))
	info = managedFixture(t, root)
	key("\r")
	wait("stale rejection", func() bool { return strings.Contains(cap.String()[offset:], "changed") })
	if cur, ok := broker.Lookup(info.ID); !ok || len(cur.Clients) != 0 || winCount() > baseWins {
		t.Fatalf("stale run attached or opened window: %+v wins=%d", cur, winCount())
	}
	key("q")
	waitPopupClosed()
	waitZshArmed(splitB)
}
