//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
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

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/creack/pty"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// The production entry points re-exec the current binary. Exercise both the
// private supervisor and a real foreground terminal viewer in child processes.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "__ax_supervise":
			if testcmd.RunOwned(Serve) != nil {
				os.Exit(1)
			}
			os.Exit(0)
		case "__ax_run":
			// The fixture owner is already running. Join it with the launch
			// key and Session in the same argv positions as a Rex launch.
			if err := Attach(context.Background(), os.Args[3], os.Args[6], nil); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		case "handshake":
			c, err := net.DialTimeout("unix", os.Args[2], ioTimeout)
			if err != nil {
				os.Exit(1)
			}
			_ = c.SetDeadline(time.Now().Add(ioTimeout))
			if writeFrame(c, []byte(os.Args[3])) != nil {
				os.Exit(1)
			}
			frame, err := readFrame(c)
			if err != nil {
				os.Exit(1)
			}
			c.Close()
			os.Stdout.Write(frame)
			os.Exit(0)
		case "viewer", "__ax_view":
			if err := Attach(context.Background(), os.Args[2], os.Args[3], nil); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			os.Exit(0)
		case "switch":
			if _, err := term.MakeRaw(0); err != nil {
				os.Exit(1)
			}
			fmt.Print("ready")
			var first [1]byte
			_, _ = io.ReadFull(os.Stdin, first[:])
			if err := axdir.WriteFileAtomic(routePath(os.Getpid()), []byte(os.Args[2]+"\t"+os.Args[3]), 0600); err != nil {
				os.Exit(1)
			}
			_, _ = io.Copy(io.Discard, os.Stdin)
			os.Exit(0)
		case "ready-harness":
			os.Exit(runReadyHarness(os.Args[2:]))
		case "burst-harness":
			os.Exit(runBurstHarness())
		case "fit-harness":
			os.Exit(runFitHarness())
		case "fit-focus-harness":
			os.Exit(runFitFocusHarness())
		case "fit-views-harness":
			os.Exit(runFitViewsHarness())
		case "render-grow-harness":
			os.Exit(runRenderGrowHarness())
		case "ttycaps-harness":
			os.Exit(runTTYCapsHarness(os.Args[2]))
		case "zoom-harness":
			os.Exit(runZoomHarness())
		case "mouse-harness":
			os.Exit(runMouseHarness(os.Args[2]))
		case "split-paint-harness":
			os.Exit(runSplitPaintHarness())
		case "focus-stability-harness":
			os.Exit(runFocusStabilityHarness())
		case "forged-mouse":
			os.Exit(runForgedMouseClient(os.Args[2], os.Args[3]))
		case "hookstate":
			if len(os.Args) == 3 && os.Getenv("AX_TEST_CLAUDE_HOOK") == "1" {
				if closeFeed := PublishClaudeHook(os.Getenv("AX_TEST_HOOK_ID"), os.Args[2]); closeFeed != nil {
					closeFeed()
				}
				os.Exit(0)
			}
			if len(os.Args) == 3 && os.Getenv("AX_TEST_CLAUDE_STALE") != "" {
				os.Exit(runClaudeStaleHook(os.Getenv("AX_TEST_HOOK_ID"), os.Args[2], os.Getenv("AX_TEST_CLAUDE_STALE")))
			}
			if len(os.Args) >= 3 && os.Getenv("AX_TEST_CLAUDE_HOOK_EXTRA") == "1" {
				if closeFeed := PublishClaudeHook(os.Getenv("AX_TEST_HOOK_ID"), os.Args[2]); closeFeed != nil {
					closeFeed()
				}
				os.Exit(0)
			}
		case "claude-hook-owner":
			os.Exit(runClaudeHookOwner(os.Args[2:]))
		case "native-client":
			os.Exit(runNativeClientHelper(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

func isolate(t testing.TB) Spec {
	t.Helper()
	root := filepath.Join(t.TempDir(), strings.Repeat("long-state-", 14))
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	dir, err := runtimeDir(true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	testcmd.OwnSupervisors(t)
	return Spec{ID: uuid.NewString(), Harness: "fixture", Dir: t.TempDir(), Env: os.Environ(), Cols: 80, Rows: 24,
		Argv: []string{"/bin/sh", "-c", `stty -echo; printf 'ready'; while IFS= read -r line; do case "$line" in size) stty size;; quit) printf 'finished'; exit;; *) printf '<%s>' "$line";; esac; done`}}
}

func start(t testing.TB, spec Spec) Info {
	t.Helper()
	info, err := Start(t.Context(), spec)
	if err != nil || info.PID <= 1 || info.ID != spec.ID || info.RunID == "" {
		t.Fatalf("start: %+v, %v", info, err)
	}
	return info
}

func open(t *testing.T, info Info) *Client {
	t.Helper()
	c, err := Open(t.Context(), info.ID, info.RunID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// Closing a PTY does not necessarily interrupt a blocked read. Poll the
// nonblocking descriptor directly, without Fd undoing O_NONBLOCK on Linux.
func readPTYBefore(f *os.File, buf []byte, deadline time.Time) (int, error) {
	raw, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var readErr error
	err = raw.Control(func(fd uintptr) {
		flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0)
		if err != nil {
			readErr = err
			return
		}
		if flags&unix.O_NONBLOCK == 0 {
			if readErr = unix.SetNonblock(int(fd), true); readErr != nil {
				return
			}
			defer unix.SetNonblock(int(fd), false)
		}
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			left := time.Until(deadline)
			if left <= 0 {
				readErr = os.ErrDeadlineExceeded
				return
			}
			ready, err := unix.Poll(poll, int((left+time.Millisecond-1)/time.Millisecond))
			if err == unix.EINTR || err == nil && ready == 0 {
				continue
			}
			if err != nil {
				readErr = err
				return
			}
			n, readErr = unix.Read(int(fd), buf)
			if readErr != unix.EINTR && readErr != unix.EAGAIN {
				if n == 0 && readErr == nil {
					readErr = io.EOF
				}
				return
			}
		}
	})
	return max(n, 0), errors.Join(err, readErr)
}

func TestPTYReadDeadlineAfterResize(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: 80, Rows: 24}); err != nil {
		t.Fatal(err)
	}
	// Even a regression to blocking reads must fail this test, not hang it.
	guard := time.AfterFunc(time.Second, func() { slave.Close() })
	defer guard.Stop()
	var b [1]byte
	if _, err := readPTYBefore(master, b[:], time.Now().Add(20*time.Millisecond)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("silent PTY: %v", err)
	}
	if _, err := slave.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	if n, err := readPTYBefore(master, b[:], time.Now().Add(time.Second)); err != nil || n != 1 || b[0] != 'x' {
		t.Fatalf("after deadline: n=%d data=%q err=%v", n, b, err)
	}
}

func until(t *testing.T, r io.ReadCloser, want string) string {
	t.Helper()
	const timeout = 4 * time.Second
	read := r.Read
	if f, ok := r.(*os.File); ok {
		deadline := time.Now().Add(timeout)
		read = func(buf []byte) (int, error) { return readPTYBefore(f, buf, deadline) }
	} else {
		timer := time.AfterFunc(timeout, func() { r.Close() })
		defer timer.Stop()
	}
	var out bytes.Buffer
	var buf [8192]byte
	for !bytes.Contains(out.Bytes(), []byte(want)) {
		n, err := read(buf[:])
		out.Write(buf[:n])
		if err != nil {
			t.Fatalf("wanted %q, got %q: %v", want, out.String(), err)
		}
	}
	return out.String()
}

func eventually(t *testing.T, f func() bool) {
	t.Helper()
	limit := time.Now().Add(3 * time.Second)
	for !f() {
		if time.Now().After(limit) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSupervisorCloseInherited(t *testing.T) {
	// Never sweep descriptors in the test runner itself.
	if len(os.Args) != 3 || os.Args[2] != "check-inherited" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSupervisorCloseInherited$", "check-inherited")
		cmd.ExtraFiles = []*os.File{os.Stdin, os.Stdin, os.Stdin}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("descriptor cleanup: %v: %s", err, out)
		}
		return
	}
	unix.CloseOnExec(5)
	if err := closeInherited(); err != nil {
		t.Fatal(err)
	}
	for _, fd := range []uintptr{3, 5} {
		if _, err := unix.FcntlInt(fd, unix.F_GETFD, 0); err != nil {
			t.Errorf("lost startup or private descriptor %d: %v", fd, err)
		}
	}
	if _, err := unix.FcntlInt(4, unix.F_GETFD, 0); err != unix.EBADF {
		t.Errorf("inherited control descriptor: got %v, want EBADF", err)
	}
}

func TestSupervisorPollableMaster(t *testing.T) {
	// os.Pipe gives us a Go-managed pollable descriptor even on Darwin,
	// where creack/pty normally hands back an unmanaged master.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	master, err := takePTYMaster(r)
	if err != nil {
		_ = w.Close()
		t.Fatal(err)
	}
	defer master.Close()
	s := &supervisor{master: master, display: newDisplay(80, 24), exited: make(chan struct{})}
	defer s.display.vt.Close()
	var reader sync.WaitGroup
	reader.Go(s.readOutput)
	defer func() {
		_ = w.Close()
		reader.Wait()
	}()
	if _, err := w.WriteString("\x1b[?2004hREADY"); err != nil {
		t.Fatal(err)
	}
	// Keep the writer open and silent, like a harness awaiting its first key.
	eventually(t, func() bool {
		st := s.readyStatus(Info{})
		return st.HasOutput && st.BracketedPaste && strings.Contains(s.display.text(), "READY")
	})
	if flags, err := unix.FcntlInt(master.Fd(), unix.F_GETFL, 0); err != nil || flags&unix.O_NONBLOCK == 0 {
		t.Fatalf("readiness left a blocking master: flags=%d, err=%v", flags, err)
	}
	if flags, err := unix.FcntlInt(master.Fd(), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("master can leak across exec: flags=%d, err=%v", flags, err)
	}
}

func TestHeadlessReconnectOrderingResizeAndExit(t *testing.T) {
	spec := isolate(t)
	i := start(t, spec)
	a, b := open(t, i), open(t, i)
	until(t, a, "ready")
	until(t, b, "ready")
	if got, ok := Lookup(i.ID); !ok || len(got.Clients) != 0 || got.PID != i.PID {
		t.Fatalf("web viewers became owners: %+v", got)
	}
	if err := a.Resize(94, 31); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("size\r")); err != nil {
		t.Fatal(err)
	}
	until(t, a, "31 94")
	until(t, b, "31 94")
	a.Close()
	eventually(t, func() bool {
		if _, err := b.Write([]byte("size\r")); err != nil {
			t.Fatal(err)
		}
		return strings.Contains(until(t, b, "\n"), "24 80")
	})
	var wg sync.WaitGroup
	for _, msg := range []string{"first", "second"} {
		wg.Go(func() {
			if err := Send(t.Context(), i.ID, i.RunID, msg, true, false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	out := until(t, b, ">")
	if strings.Count(out, ">") == 1 {
		out += until(t, b, ">")
	}
	if out != "<first><second>" && out != "<second><first>" {
		t.Fatalf("interleaved submissions: %q", out)
	}
	b.Close()
	if err := Send(t.Context(), i.ID, i.RunID, "detached", false, false); err != nil {
		t.Fatal(err)
	}
	c := open(t, i)
	until(t, c, "<second>")
	if _, err := c.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	until(t, c, "<detached>")
	_, _ = c.Write([]byte("quit\r"))
	until(t, c, "finished")
	eventually(t, func() bool { return len(List()) == 0 })
	// The supervisor closes its socket before releasing the Session claim.
	eventually(t, func() bool {
		release, err := live.Claim(i.ID)
		if errors.Is(err, axdir.ErrLocked) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		release()
		return true
	})
	next := start(t, spec)
	if next.RunID == i.RunID || Stop(t.Context(), i.ID, i.RunID) == nil || Send(t.Context(), i.ID, "", "wrong", true, false) == nil {
		t.Fatal("accepted stale or unpinned action")
	}
	until(t, open(t, next), "ready")
}

func TestTerminalPeerAndDetach(t *testing.T) {
	i := start(t, isolate(t))
	cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", i.ID, i.RunID)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 70, Rows: 26})
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	until(t, master, "ready")
	if got, ok := Lookup(i.ID); !ok || !slices.Equal(got.Clients, []int{cmd.Process.Pid}) {
		t.Fatalf("viewer not verified: %+v", got)
	}
	_, _ = master.Write([]byte("typed\r"))
	until(t, master, "<typed>")
	_, _ = master.Write([]byte{0x1d})
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		got, ok := Lookup(i.ID)
		return ok && got.PID == i.PID && len(got.Clients) == 0
	})
	until(t, open(t, i), "<typed>")
}

func TestConcurrentLaunchAndPrivateRuntime(t *testing.T) {
	spec := isolate(t)
	var wg sync.WaitGroup
	winners := make(chan Info, 3)
	for range cap(winners) {
		wg.Go(func() {
			if info, err := Start(t.Context(), spec); err == nil {
				winners <- info
			}
		})
	}
	wg.Wait()
	close(winners)
	if len(winners) != 1 {
		t.Errorf("got %d owners", len(winners))
	}
	for i := range winners {
		dir, _ := runtimeDir(false)
		path := filepath.Join(dir, i.RunID+".sock")
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0600 || st.Mode()&os.ModeSocket == 0 {
			t.Errorf("unsafe endpoint: %v, %v", st, err)
		}
		if err := Stop(t.Context(), i.ID, i.RunID); err != nil {
			t.Error(err)
		}
		eventually(t, func() bool { _, err := os.Stat(path); return errors.Is(err, os.ErrNotExist) })
	}
	if err := live.StartDirect(spec.ID, os.Getpid(), "external"); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(t.Context(), spec); err == nil {
		t.Fatal("started over an external live owner")
	}
}

func TestStaleSocketAndUnsafeDirectory(t *testing.T) {
	isolate(t)
	dir, _ := runtimeDir(false)
	path := filepath.Join(dir, strings.Repeat("a", 32)+".sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	l.Close()
	if len(List()) != 0 {
		t.Fatal("returned stale socket")
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused socket not collected")
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeDir(true); err == nil {
		t.Fatal("accepted accessible runtime directory")
	}
}

func routePath(pid int) string { return axdir.StatePath("omp-tui", strconv.Itoa(pid)) }

func TestPassiveViewerIdentityChange(t *testing.T) {
	for _, change := range []string{"switch", "missing", "blank"} {
		t.Run(change, func(t *testing.T) {
			spec := isolate(t)
			spec.Harness = "omp"
			i := start(t, spec)
			if err := live.StartOMP(i.ID, i.PID); err != nil {
				t.Fatal(err)
			}
			path := routePath(i.PID)
			report := func(id string) {
				t.Helper()
				if err := axdir.WriteFileAtomic(path, []byte(i.ID+"\t"+id), 0600); err != nil {
					t.Fatal(err)
				}
			}
			defer report(i.ID)

			// Join before the first report. Cover both raw output and a
			// projected screen, with a real physical viewer between them.
			first := open(t, i)
			until(t, first, "ready")
			cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", i.ID, i.RunID)
			tty, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
			if err != nil {
				t.Fatal(err)
			}
			defer tty.Close()
			defer func() {
				_, _ = tty.Write([]byte{0x1d})
				if err := cmd.Wait(); err != nil {
					t.Error(err)
				}
			}()
			until(t, tty, "ready")
			second := open(t, i)
			until(t, second, "ready")
			report(i.ID)
			// No lookup or ID-bound input observes this first proof or
			// the subsequent change. Only the PTY output path sees them.
			if _, err := tty.Write([]byte("same\r")); err != nil {
				t.Fatal(err)
			}
			for _, r := range []io.ReadCloser{first, second, tty} {
				until(t, r, "<same>")
			}
			switch change {
			case "switch":
				report(uuid.NewString())
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "blank":
				report("")
			}
			if _, err := tty.Write([]byte("private\r")); err != nil {
				t.Fatal(err)
			}
			until(t, tty, "<private>")
			for _, c := range []*Client{first, second} {
				_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				if data, err := io.ReadAll(c); err != nil || len(data) != 0 {
					t.Fatalf("passive viewer received output or stayed connected: %q, %v", data, err)
				}
			}
			if _, err := tty.Write([]byte("still-here\r")); err != nil {
				t.Fatal(err)
			}
			until(t, tty, "<still-here>")
		})
	}
}

func TestIdentitySwitchGapAndReacquire(t *testing.T) {
	spec := isolate(t)
	spec.Harness = "omp"
	spec.LaunchKey = uuid.NewString()
	i := start(t, spec)
	a, b := i.ID, uuid.NewString()
	if err := live.StartOMP(a, i.PID); err != nil {
		t.Fatal(err)
	}
	report := func(id string) {
		if err := axdir.WriteFileAtomic(routePath(i.PID), []byte(a+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	report(a)
	c := open(t, i)
	until(t, c, "ready")
	report(b)
	if _, ok := LookupRouted(a); ok {
		t.Fatal("cached route trusted after /new")
	}
	if _, ok := LookupRouted(b); !ok {
		t.Fatal("observing /new did not publish the new route")
	}
	if got, ok := Lookup(b); !ok || got.LaunchID != a || got.RunID != i.RunID || got.LaunchKey != spec.LaunchKey || got.LaunchKey != i.LaunchKey {
		t.Fatalf("switch lost owner: %+v", got)
	}
	if !live.IsOMPLaunch(a) || !live.IsOMPLaunch(b) {
		t.Fatal("OMP alias veto missing after /new")
	}
	if _, ok := Lookup(a); ok || Stop(t.Context(), a, i.RunID) == nil || Send(t.Context(), a, i.RunID, "stale", true, false) == nil {
		t.Fatal("old ID still addressable")
	}
	if _, err := c.Write([]byte("old viewer")); err == nil {
		t.Fatal("old web viewer could still type")
	}
	unlock, err := live.Claim(a)
	if err != nil {
		t.Fatalf("old ID still locked: %v", err)
	}
	unlock()
	if _, err := Start(t.Context(), spec); err == nil {
		t.Fatal("restored old invocation after /new")
	}
	fresh := spec
	fresh.LaunchKey = uuid.NewString()
	second := start(t, fresh)
	if err := Stop(t.Context(), second.ID, second.RunID); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(routePath(i.PID)); err != nil {
		t.Fatal(err)
	}
	if len(List()) != 0 {
		t.Fatal("lost evidence resurrected launch ID")
	}
	if runs := Census(); len(runs) != 1 || runs[0].ID != "" || runs[0].RunID != i.RunID || runs[0].PID != i.PID {
		t.Fatalf("lost detached generation during identity gap: %+v", runs)
	}
	if seq, err := SendReady(t.Context(), b, i.RunID, "stale", 0); seq != 0 || !errors.Is(err, errStale) {
		t.Fatalf("guarded send during identity gap: seq=%d, err=%v", seq, err)
	}
	dir, _ := runtimeDir(false)
	if _, err := os.Lstat(hintPath(dir, b)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("evidence gap retained route: %v", err)
	}
	if _, err := Start(t.Context(), spec); err == nil {
		t.Fatal("restored old invocation during evidence gap")
	}
	if unlock, err := live.Claim(b); err == nil {
		unlock()
		t.Fatal("lost claim through evidence gap")
	}
	report("")
	if len(List()) != 0 {
		t.Fatal("blank report restored the launch ID")
	}
	report(a)
	if got, ok := Lookup(a); !ok || got.PID != i.PID {
		t.Fatal("did not reacquire original ID")
	}
	if unlock, err := live.Claim(a); err == nil {
		unlock()
		t.Fatal("original ID not locked again")
	}
	if !live.IsOMPLaunch(b) {
		t.Fatal("released OMP identity lost its alias veto")
	}
	if _, err := Start(t.Context(), spec); err == nil {
		t.Fatal("duplicate managed owner")
	}
}

func TestReplayAndSingleDeviceResponder(t *testing.T) {
	d := newDisplay(80, 24)
	defer d.vt.Close()
	d.output([]byte("gone\x1b[?1049h\x1b[2J\x1b[3;2H\x1b[31mvisible\x1b[?25l\x1b[?2004h\x1b]52;c;secret"))
	add := func() *viewer {
		v, err := d.join(nil, 0, request{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	a, b := add(), add()
	d.output([]byte("payload\a\x1b[6n"))
	for _, v := range []*viewer{a, b} {
		for range 2 {
			frame := nextPaint(t, v)
			for _, bad := range []string{"gone", "secret", "payload", "\x1b]", "\x1b[6n"} {
				if bytes.Contains(frame, []byte(bad)) {
					t.Fatalf("unsafe replay: %q", frame)
				}
			}
			for _, want := range []string{"visible", "\x1b[?1049h", "\x1b[?25l", "\x1b[?2004h"} {
				if !bytes.Contains(frame, []byte(want)) {
					t.Fatalf("lost %q in %q", want, frame)
				}
			}
		}
	}
	d.output([]byte("\x1b[6"))
	d.output([]byte("nmore"))
	if got := string(nextPaint(t, a)) + string(nextPaint(t, a)); got != "\x1b[6nmore" {
		t.Fatalf("primary lost device query: %q", got)
	}
	if got := string(nextPaint(t, b)); strings.Contains(got, "\x1b[6n") || !strings.Contains(got, "more") {
		t.Fatalf("secondary repeated query or lost render: %q", got)
	}
}

func TestStagedWhenSwitchOccursDuringPaste(t *testing.T) {
	spec := isolate(t)
	spec.Harness = "omp"
	other := uuid.NewString()
	spec.Argv = []string{os.Args[0], "switch", spec.ID, other}
	i := start(t, spec)
	if err := live.StartOMP(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	until(t, open(t, i), "ready")
	err := Send(t.Context(), i.ID, i.RunID, strings.Repeat("x", 256<<10), true, false)
	if !errors.Is(err, ErrStaged) {
		t.Fatalf("expected staged failure, got %v", err)
	}
	if _, ok := Lookup(other); !ok {
		t.Fatal("native switch not observed")
	}
	for _, id := range []string{i.ID, other} {
		if history := LookupClients(t.Context(), i.Harness, id, ""); history != nil && history.LastInteraction != nil {
			t.Fatalf("staged failure credited to %s: %+v", id, history.LastInteraction)
		}
	}
}

func TestSupervisorUsesSpecEnvironmentAndStopsGroup(t *testing.T) {
	spec := isolate(t)
	state := os.Getenv("XDG_STATE_HOME")
	spec.Argv = []string{"/bin/sh", "-c", `trap 'exit 0' TERM; /bin/sh -c 'trap "" TERM HUP; echo $$ > child; exec sleep 30' & wait`}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	i := start(t, spec)
	if _, ok := Lookup(i.ID); ok {
		t.Fatal("supervisor used launcher state rather than Spec.Env")
	}
	t.Setenv("XDG_STATE_HOME", state)
	if _, ok := Lookup(i.ID); !ok {
		t.Fatal("owner missing from harness state root")
	}
	var child int
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(spec.Dir, "child"))
		child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return child > 1 && !live.ProcessStartedAt(child).IsZero()
	})
	if err := Stop(t.Context(), i.ID, i.RunID); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return live.ProcessStartedAt(child).IsZero() && len(List()) == 0 })
}
