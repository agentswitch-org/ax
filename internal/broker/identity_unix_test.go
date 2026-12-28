//go:build darwin || linux

package broker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

func TestOMPLeaseAtNativeStart(t *testing.T) {
	spec := isolatedIdentity(t, "omp")
	bin := filepath.Join(spec.Dir, "selected omp")
	spec.Argv = []string{"ax", "__ax_child", spec.ID, "omp", "omp", bin, "--resume", "saved.jsonl"}
	spec.Env = []string{"HOME=" + spec.Dir, "PATH=" + spec.Dir, "PI_CODING_AGENT_DIR=" + spec.Dir}
	t.Setenv("PATH", spec.Dir)
	if err := os.WriteFile(filepath.Join(spec.Dir, "omp"), []byte("#!/bin/sh\necho '{\"held\":[],\"unknown\":[]}'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ script, want string }{
		{"", "missing"},
		{`echo '{"held":["busy"],"unknown":[]}'`, "already holds"},
		{`echo '{"held":[],"unknown":["busy"]}'`, "unknown lease"},
		{`echo '{"held":[]}'`, "malformed"},
		{`echo not-json`, "malformed"},
		{`echo 'private stderr' >&2; exit 17`, "exit status 17"},
		{`exec /bin/sleep 10`, "timed out"},
		{`test "$PWD" = "$PI_CODING_AGENT_DIR" && test "$*" = "session lease --json -- ` + spec.ID + `" && echo '{"held":[],"unknown":[]}'`, ""},
	} {
		if tc.script != "" {
			if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+tc.script+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		err := checkNativeStart(spec, nil)
		if (err == nil) != (tc.want == "") || err != nil && (!strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "private stderr")) {
			t.Fatalf("%s: %v", tc.want, err)
		}
	}
}

func TestSupervisorRejectedStart(t *testing.T) {
	const launch = "ses_launch"
	if report := os.Getenv("AX_TEST_STARTUP_REPORT"); report != "" {
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		defer signal.Stop(term)
		child := exec.Command("/bin/sleep", "8")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		path := axdir.StatePath("opencode-tui", strconv.Itoa(os.Getpid()))
		if err := axdir.WriteFileExclusive(path, []byte(report), 0600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-term:
		case <-time.After(5 * time.Second):
			t.Fatal("rejected harness not terminated")
		}
		requireClaimHeld(t, launch)
		// Exceed the PTY buffer while shutting down. The supervisor must
		// still be draining, not waiting for us with the reader stopped.
		if _, err := os.Stdout.WriteString(strings.Repeat("x", 128<<10)); err != nil {
			t.Fatal(err)
		}
		identityFile(t, "terminated", strconv.Itoa(child.Process.Pid))
		return
	}
	for _, report := range []string{"invalid", "ses_busy"} {
		t.Run(report, func(t *testing.T) {
			spec := isolate(t)
			spec.Harness, spec.ID, spec.LaunchKey = "opencode", launch, "rejected"
			spec.Env = append(spec.Env, "AX_TEST_STARTUP_REPORT="+report)
			spec.Argv = []string{os.Args[0], "-test.run=^TestSupervisorRejectedStart$"}
			release, err := live.Claim("ses_busy")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			var leader int
			err = supervise(t.Context(), spec, w, func(pid int) (string, error) {
				// Synchronize only the initial executable probe; use the real
				// native report, process identity and claim checks.
				leader = pid
				eventually(t, func() bool {
					_, err := os.Stat(axdir.StatePath("opencode-tui", strconv.Itoa(pid)))
					return err == nil
				})
				return live.ProcessExePathErr(pid)
			})
			if !errors.Is(err, errStale) || leader <= 1 || !live.ProcessStartedAt(leader).IsZero() {
				t.Fatalf("failed launch left leader %d or wrong result: %v", leader, err)
			}
			data, err := os.ReadFile(filepath.Join(spec.Dir, "terminated"))
			child, parseErr := strconv.Atoi(string(data))
			if err != nil || parseErr != nil || child <= 1 {
				t.Fatalf("missing shutdown confirmation: %q, %v", data, err)
			}
			eventually(t, func() bool { return live.ProcessStartedAt(child).IsZero() })
			requireClaimHeld(t, "ses_busy")
			unlock, err := live.Claim(launch)
			if err != nil {
				t.Fatal(err)
			}
			unlock()
			dir, _ := runtimeDir(false)
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("startup artifacts: %v, %v", entries, err)
			}
		})
	}
}

// startSupervisePipe runs supervise in-process using Serve's startup-pipe
// contract: w is closed by the supervisor goroutine and early errors are both
// written to w and recorded before done closes. Startup and cleanup waits are
// bounded by run ID and channel timeout without signaling by numeric PID.
func startSupervisePipe(spec Spec, readExe exeReader, startTimeout time.Duration) (Info, func(testing.TB), error) {
	r, w, err := os.Pipe()
	if err != nil {
		return Info{}, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	var supErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer w.Close()
		err := supervise(ctx, spec, w, readExe)
		if err != nil {
			_ = writeMessage(w, result(Info{}, err))
		}
		supErr = err
	}()
	_ = r.SetReadDeadline(time.Now().Add(startTimeout))
	var rep reply
	readErr := readMessage(r, &rep)
	_ = r.Close()
	if readErr != nil || rep.err() != nil {
		cancel()
		wait := time.NewTimer(2 * time.Second)
		defer wait.Stop()
		select {
		case <-done:
			if supErr != nil {
				return Info{}, nil, fmt.Errorf("supervise start failed (rep=%+v readErr=%v): %w", rep, readErr, supErr)
			}
			return Info{}, nil, fmt.Errorf("supervise start failed: rep=%+v readErr=%v repErr=%v", rep, readErr, rep.err())
		case <-wait.C:
			return Info{}, nil, fmt.Errorf("supervise start failed and did not exit within 2s: rep=%+v readErr=%v", rep, readErr)
		}
	}
	info := rep.Info
	cleanup := func(tb testing.TB) {
		tb.Helper()
		cancel()
		wait := time.NewTimer(2 * time.Second)
		defer wait.Stop()
		select {
		case <-done:
			if supErr != nil {
				tb.Errorf("supervise exited with error: %v", supErr)
			}
		case <-wait.C:
			tb.Error("supervise did not exit within 2s after cancellation")
		}
	}
	return info, cleanup, nil
}

func startSupervised(t *testing.T, spec Spec, readExe exeReader) Info {
	t.Helper()
	info, cleanup, err := startSupervisePipe(spec, readExe, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanup(t) })
	return info
}

func isolatedCodexSpec(t *testing.T) Spec {
	t.Helper()
	base := isolatedIdentity(t, "codex")
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base.Dir, ".config"))
	spec := isolate(t)
	spec.Harness, spec.Format, spec.ID = "codex", "codex", identityA
	spec.Argv = []string{"/bin/sh", "-c", `printf 'ready\n'; read -r line`}
	return spec
}

func TestSupervisorDisconnectedLauncher(t *testing.T) {
	spec := isolate(t)
	spec.Argv = []string{"/bin/sh", "-c", `printf ready; exec sleep 8`}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	defer w.Close()
	done := make(chan error, 1)
	go func() { done <- supervise(t.Context(), spec, w, live.ProcessExePathErr) }()
	var owner Info
	eventually(t, func() bool {
		var ok bool
		owner, ok = LookupRouted(spec.ID)
		return ok
	})
	until(t, open(t, owner), "ready")
	if err := Stop(t.Context(), spec.ID, owner.RunID); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStartupExecutableGap(t *testing.T) {
	pid := os.Getpid()
	birth := live.ProcessStartedAt(pid)
	if birth.IsZero() {
		t.Fatal("missing test process birth")
	}
	transientErr := fmt.Errorf("%w: %w", live.ErrProcessReadTransient, unix.EIO)
	for _, tc := range []struct {
		name      string
		birth     time.Time
		firstErr  error
		exe       string
		secondErr error
		veto      bool
		want      string
		wantCalls int
	}{
		{"exec in progress", birth, transientErr, "/bin/sh", nil, false, "ses_launch", 2},
		{"permanent error no retry", birth, unix.EPERM, "/bin/sh", nil, false, "", 1},
		{"unreadable empty no retry", birth, nil, "", nil, false, "", 1},
		{"unknown generation no retry", time.Time{}, transientErr, "/bin/sh", nil, false, "", 0},
		{"replaced generation no retry", birth.Add(-time.Second), transientErr, "/bin/sh", nil, false, "", 1},
		{"native veto", birth, transientErr, "/bin/sh", nil, true, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := isolatedIdentity(t, "opencode")
			spec.ID = "ses_launch"
			s := supervisor{spec: spec, dir: t.TempDir(), claimed: spec.ID, display: newDisplay(80, 24),
				info: Info{PID: pid, LaunchID: spec.ID, RunID: strings.Repeat("a", 32)}}
			defer s.display.vt.Close()
			if tc.veto {
				identityFile(t, axdir.StatePath("opencode-tui", strconv.Itoa(pid)), "")
			}
			calls := 0
			info, err := s.observeWith(func(pid int) (string, error) {
				return readPinnedExe(pid, tc.birth, nil, func(int) (string, error) {
					calls++
					if calls == 1 && tc.firstErr != nil {
						return "", tc.firstErr
					}
					return tc.exe, tc.secondErr
				})
			}, true)
			run, _ := readHint(hintPath(s.dir, spec.ID))
			if tc.want == "" {
				if !errors.Is(err, errStale) || info.ID != "" || run != "" {
					t.Fatalf("stale launch was addressable: %+v, err=%v, route=%q", info, err, run)
				}
			} else if err != nil || info.ID != tc.want || run != s.info.RunID {
				t.Fatalf("lost launch owner: %+v, err=%v, route=%q", info, err, run)
			}
			if tc.wantCalls >= 0 && calls != tc.wantCalls {
				t.Fatalf("read calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestObserveTransientExecutableGapPreservesColdStartAndFailClosed(t *testing.T) {
	pid := os.Getpid()
	birth := live.ProcessStartedAt(pid)
	if birth.IsZero() {
		t.Fatal("missing test process birth")
	}
	transientErr := fmt.Errorf("%w: %w", live.ErrProcessReadTransient, unix.EIO)

	t.Run("recovers mid-exec EIO during post-startup observe and Op tty", func(t *testing.T) {
		spec := isolatedIdentity(t, "codex")
		spec.ID = identityA
		var failCount atomic.Int32
		s := &supervisor{
			spec: spec, dir: t.TempDir(), claimed: spec.ID, display: newDisplay(80, 24),
			exited: make(chan struct{}), birth: birth, pinnedBirth: true,
			info: Info{PID: pid, LaunchID: spec.ID, RunID: strings.Repeat("b", 32), Harness: "codex", Format: "codex"},
			readExe: func(int) (string, error) {
				if failCount.Add(1) <= 2 {
					return "", transientErr
				}
				return "/bin/sh", nil
			},
		}
		defer s.display.vt.Close()

		// Initial observation succeeds on attempt 3 after 2 transient EIOs.
		info, err := s.observeWith(s.leaderExe(), true)
		if err != nil || info.ID != spec.ID || s.proved {
			t.Fatalf("initial observe: info=%+v err=%v proved=%v", info, err, s.proved)
		}
		// Simulate a second exec (ax __ax_child -> codex) hitting EIO during Op tty s.observe().
		failCount.Store(0)
		info, err = s.observe()
		if err != nil || info.ID != spec.ID || s.proved {
			t.Fatalf("post-startup observe failed mid-exec: info=%+v err=%v proved=%v", info, err, s.proved)
		}
		if run, _ := readHint(hintPath(s.dir, spec.ID)); run != s.info.RunID {
			t.Fatalf("route lost after transient recovery: %q", run)
		}
	})

	t.Run("unrecovered transient EIO fails closed without poisoning s.proved or reusing stale exe", func(t *testing.T) {
		spec := isolatedIdentity(t, "opencode")
		spec.ID = "ses_launch"
		var mode atomic.Int32 // 0=ok, 1=always-transient, 2=permanent-error
		s := &supervisor{
			spec: spec, dir: t.TempDir(), claimed: spec.ID, display: newDisplay(80, 24),
			exited: make(chan struct{}), birth: birth, pinnedBirth: true,
			info: Info{PID: pid, LaunchID: spec.ID, RunID: strings.Repeat("c", 32), Harness: "opencode", Format: "opencode"},
			readExe: func(int) (string, error) {
				switch mode.Load() {
				case 0:
					return "/bin/sh", nil
				case 1:
					return "", transientErr
				default:
					return "", unix.EPERM
				}
			},
		}
		defer s.display.vt.Close()

		// Cold-start initial observation succeeds.
		if info, err := s.observeWith(s.leaderExe(), true); err != nil || info.ID != spec.ID {
			t.Fatalf("initial observe: %+v, %v", info, err)
		}
		// Attach a passive web viewer that must be revoked on any unreadable gap.
		server, peer := net.Pipe()
		defer peer.Close()
		v := &viewer{id: spec.ID, conn: server, out: newViewerQueue(), done: make(chan struct{})}
		s.display.viewers = []*viewer{v}

		// Sustained transient EIO past the bound must fail closed, clear route, revoke viewer,
		// and NOT poison s.proved into a permanent orphan.
		mode.Store(1)
		info, err := s.observe()
		if !errors.Is(err, errStale) || info.ID != "" {
			t.Fatalf("unrecovered transient must fail closed: info=%+v err=%v", info, err)
		}
		if v.id != "" {
			t.Fatal("passive viewer was not revoked during unreadable gap")
		}
		if run, _ := readHint(hintPath(s.dir, spec.ID)); run != "" {
			t.Fatalf("route remained published during unreadable gap: %q", run)
		}
		if s.proved {
			t.Fatal("missing evidence during transient EIO permanently set s.proved")
		}

		// Once exec finishes, fresh same-birth proof recovers cold start.
		mode.Store(0)
		info, err = s.observe()
		if err != nil || info.ID != spec.ID || s.proved {
			t.Fatalf("supervisor stayed orphaned after exec completed: info=%+v err=%v proved=%v", info, err, s.proved)
		}

		// A real native veto still permanently sets s.proved even if removed later.
		route := axdir.StatePath("opencode-tui", strconv.Itoa(pid))
		identityFile(t, route, "")
		if info, err := s.observe(); !errors.Is(err, errStale) || info.ID != "" || !s.proved {
			t.Fatalf("real native veto did not end cold-start grace: info=%+v err=%v proved=%v", info, err, s.proved)
		}
		if err := os.Remove(route); err != nil {
			t.Fatal(err)
		}
		if info, err := s.observe(); !errors.Is(err, errStale) || info.ID != "" {
			t.Fatalf("removed veto resurrected launch ID: info=%+v err=%v", info, err)
		}

		// A transient EIO after s.proved == true keeps s.proved == true and fails closed.
		mode.Store(1)
		if info, err := s.observe(); !errors.Is(err, errStale) || info.ID != "" || !s.proved {
			t.Fatalf("post-proof transient reset s.proved or succeeded: info=%+v err=%v proved=%v", info, err, s.proved)
		}

		// A permanent read error must never fall back to a previously read exe.
		mode.Store(2)
		if info, err := s.observe(); !errors.Is(err, errStale) || info.ID != "" {
			t.Fatalf("permanent read error reused stale exe: info=%+v err=%v", info, err)
		}
	})

	t.Run("exited supervisor aborts transient recovery immediately", func(t *testing.T) {
		exited := make(chan struct{})
		calls := 0
		start := time.Now()
		go func() {
			time.Sleep(2 * time.Millisecond)
			close(exited)
		}()
		exe, err := readPinnedExe(pid, birth, exited, func(int) (string, error) {
			calls++
			return "", transientErr
		})
		if exe != "" || !errors.Is(err, errStale) || time.Since(start) > 30*time.Millisecond || calls == 0 {
			t.Fatalf("exit did not abort transient wait promptly: exe=%q err=%v calls=%d dur=%v", exe, err, calls, time.Since(start))
		}
	})

	t.Run("outputIdentity fails closed without poisoning s.proved on transient EIO", func(t *testing.T) {
		spec := isolatedIdentity(t, "codex")
		spec.ID = identityA
		s := &supervisor{
			spec: spec, dir: t.TempDir(), claimed: spec.ID, display: newDisplay(80, 24),
			exited: make(chan struct{}), birth: birth, pinnedBirth: true,
			info: Info{PID: pid, LaunchID: spec.ID, RunID: strings.Repeat("d", 32), Harness: "codex", Format: "codex"},
			readExe: func(int) (string, error) {
				return "", transientErr
			},
		}
		defer s.display.vt.Close()
		s.display.Lock()
		got := s.outputIdentity()
		s.display.Unlock()
		if got != "" || s.proved {
			t.Fatalf("outputIdentity = %q, proved = %v; want empty without poisoning proved", got, s.proved)
		}
	})

	t.Run("real Op tty attachment through socket recovers mid-exec EIO and rejects wrong IDs", func(t *testing.T) {
		spec := isolatedCodexSpec(t)
		var started atomic.Bool
		var injectRemaining atomic.Int32
		var injected atomic.Int32
		var postStartCalls atomic.Int32
		info := startSupervised(t, spec, func(pid int) (string, error) {
			if started.Load() {
				postStartCalls.Add(1)
				for {
					rem := injectRemaining.Load()
					if rem <= 0 {
						break
					}
					if injectRemaining.CompareAndSwap(rem, rem-1) {
						injected.Add(1)
						return "", transientErr
					}
				}
			}
			return live.ProcessExePathErr(pid)
		})
		started.Store(true)

		if runtime.GOOS == "darwin" {
			// Darwin pins leader birth in supervise so transient mid-exec EIOs
			// recover inline while still rejecting wrong ID and RunID.
			injectRemaining.Store(2)
		} else {
			// Linux does not run readPinnedExe inside supervise: a transient
			// read error must fail closed without poisoning cold-start grace.
			injectRemaining.Store(1)
			if c, err := Open(t.Context(), info.ID, info.RunID, 80, 24); err == nil {
				c.Close()
				t.Fatal("accepted attachment during transient unreadable exe")
			}
			if got := injected.Load(); got != 1 {
				t.Fatalf("expected 1 injected transient error on fail-closed Open, got %d", got)
			}
		}

		// Wrong ID and wrong RunID must still be rejected strictly.
		if c, err := Open(t.Context(), identityB, info.RunID, 80, 24); err == nil {
			c.Close()
			t.Fatal("accepted wrong session ID")
		}
		if c, err := Open(t.Context(), info.ID, strings.Repeat("0", 32), 80, 24); err == nil {
			c.Close()
			t.Fatal("accepted wrong run ID")
		}
		if runtime.GOOS == "darwin" {
			if got := injected.Load(); got != 2 {
				t.Fatalf("expected 2 injected EIOs during wrong-ID rejection, got %d", got)
			}
			// Real terminal viewer (Op tty) must succeed across injected mid-exec EIOs.
			injectRemaining.Store(2)
		}
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", info.ID, info.RunID)
		master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
		if err != nil {
			t.Fatal(err)
		}
		defer master.Close()
		until(t, master, "ready")
		_, _ = master.Write([]byte{0x1d})
		if err := cmd.Wait(); err != nil {
			t.Fatalf("tty viewer exit: %v", err)
		}
		if runtime.GOOS == "darwin" {
			if got := injected.Load(); got != 4 {
				t.Fatalf("expected 2 injected EIOs during Op tty attachment (4 total), got %d", got)
			}
			if got := postStartCalls.Load(); got < 6 {
				t.Fatalf("expected injected EIO recovery during post-startup observe, got %d calls", got)
			}
		} else if got := postStartCalls.Load(); got < 3 {
			t.Fatalf("expected post-startup observe calls across fail-closed, rejection, and Op tty, got %d", got)
		}
	})

	t.Run("supervise early startup error closes pipe and preserves actual error without hanging", func(t *testing.T) {
		spec := isolatedCodexSpec(t)
		start := time.Now()
		_, cleanup, err := startSupervisePipe(spec, func(int) (string, error) {
			return "", unix.EPERM
		}, 3*time.Second)
		if cleanup != nil {
			defer cleanup(t)
		}
		if !errors.Is(err, errStale) {
			t.Fatalf("expected errStale on permanent read error, got %v", err)
		}
		if dur := time.Since(start); dur > 2*time.Second {
			t.Fatalf("early supervise error stalled startup read for %v", dur)
		}
	})
}

// Run isolated test processes as the native client and its npm wrapper.
// No agent, real store or existing PTY is used.
func TestIdentityNativeWriter(t *testing.T) {
	if role := os.Getenv("AX_TEST_IDENTITY_WRITER"); role != "" {
		root := os.Getenv("HOME")
		if client, wrapped := strings.CutPrefix(role, "node:"); wrapped {
			command := func(name, role string) *exec.Cmd {
				cmd := exec.Command(filepath.Join(root, name), "-test.run=^TestIdentityNativeWriter$")
				cmd.Env = append(os.Environ(), "AX_TEST_IDENTITY_WRITER="+role)
				cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
				return cmd
			}
			client, sibling, _ := strings.Cut(client, "+")
			if sibling != "" {
				// The sibling has no native report. Two clients must still
				// veto the match, even when only one owns a writer lock.
				other := command(sibling, "silent")
				if err := other.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					_ = other.Process.Kill()
					_ = other.Wait()
				}()
			}
			child := command(client, client)
			if client == "nested" {
				child = command("utility", "node:codex")
			}
			if err := child.Run(); err != nil {
				t.Fatal(err)
			}
			return
		}
		if role == "silent" {
			time.Sleep(10 * time.Second) // killed and reaped by the wrapper
			return
		}
		open := func(path string) {
			identityFile(t, path, "")
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			if err := axdir.Lock(f, false); err != nil {
				t.Fatal(err)
			}
		}
		switch role {
		case "agy":
			open(filepath.Join(root, ".gemini", "antigravity-cli", "presence", identityB+".lock"))
		case "opencode":
			identityFile(t, filepath.Join(root, "client.pid"), strconv.Itoa(os.Getpid()))
			identityFile(t, axdir.StatePath("opencode-tui", strconv.Itoa(os.Getpid())), "ses_active")
		default:
			open(filepath.Join(root, ".codex", "thread-writer-locks", identityB+".lock"))
			open(filepath.Join(root, ".codex", "sessions", "2026", "01", "01", "rollout-date-"+identityB+".jsonl"))
		}
		fmt.Println("ready")
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		return
	}
	for _, tc := range []struct {
		role, format, want string
		verified           bool
	}{
		{"agy", "agy", identityB, true},
		{"codex", "codex", identityB, true},
		{"node:codex", "codex", identityB, true},
		{"node:codex+utility", "codex", identityB, true},
		{"node:opencode+utility", "opencode", "ses_active", true},
		{"node:codex+codex", "codex", identityA, false},
		{"node:opencode+opencode", "opencode", identityA, false},
		{"node:codex+opencode", "codex", identityA, false},
		{"node:nested", "codex", identityA, false},
	} {
		t.Run(tc.role, func(t *testing.T) {
			s := isolatedIdentity(t, tc.format)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"agy", "codex", "opencode", "node", "utility"} {
				if err := os.Link(exe, filepath.Join(s.Dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			binary, _, _ := strings.Cut(tc.role, ":")
			cmd := exec.CommandContext(ctx, filepath.Join(s.Dir, binary), "-test.run=^TestIdentityNativeWriter$")
			cmd.Env = append(os.Environ(), "AX_TEST_IDENTITY_WRITER="+tc.role)
			master, err := pty.Start(cmd)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				_, _ = master.WriteString("\n")
				_ = cmd.Wait()
				master.Close()
			}()
			if line, err := bufio.NewReader(master).ReadString('\n'); err != nil || line != "ready\r\n" {
				t.Fatalf("client startup: %q, %v", line, err)
			}
			checkIdentity(t, s, cmd.Process.Pid, tc.want, tc.verified)
			checkIdentity(t, s, os.Getpid(), "", false)
			if tc.format == "opencode" {
				data, err := os.ReadFile(filepath.Join(s.Dir, "client.pid"))
				if err != nil {
					t.Fatal(err)
				}
				pid, err := strconv.Atoi(string(data))
				if err != nil {
					t.Fatal(err)
				}
				sup := supervisor{info: Info{PID: cmd.Process.Pid}, feed: nativeFeed{source: "opencode"}}
				event := AgentEvent{Source: "opencode", Seq: 1, Phase: "working"}
				if sup.publisher(pid, &event) != tc.verified || sup.publisher(cmd.Process.Pid, &event) {
					t.Fatal("feed accepted an ambiguous client or disagreed with the verified owner")
				}
			}
			if tc.role == "node:codex+utility" {
				// An unchanged PID must not retain authority after its
				// selected store is removed or the config becomes invalid.
				identityFile(t, os.Getenv("AX_CONFIG"), "auto_stores=false\n[[harness]]\nname='codex'\nglob=['/unselected/*.jsonl']\n")
				checkIdentity(t, s, cmd.Process.Pid, s.ID, false)
				identityFile(t, os.Getenv("AX_CONFIG"), "invalid=[")
				checkIdentity(t, s, cmd.Process.Pid, s.ID, false)
				identityFile(t, os.Getenv("AX_CONFIG"), "auto_stores=false\n")
				checkIdentity(t, s, cmd.Process.Pid, identityB, true)
			}
		})
	}
}
