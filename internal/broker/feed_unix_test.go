//go:build darwin || linux

package broker

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"golang.org/x/sys/unix"
)

func TestAgentFeedLaunchIsolation(t *testing.T) {
	for _, tc := range []struct{ format, setting, want string }{{"omp", "", "omp"}, {"pi", "0", ""}, {"claude", "1", "claude"}, {"codex", "1", ""}, {"opencode", "", "opencode"}} {
		t.Setenv("AX_AGENT_FEED", tc.setting)
		f := nativeFeed{}
		s := Spec{Format: tc.format, Env: []string{"AX_MANAGED_RUN_ID=parent", "AX_AGENT_FEED_SOCKET=parent", "AX_AGENT_FEED_SOURCE=parent", "AX_AGENT_FEED_PID=parent"}}
		env := f.prepare(s, "child", "socket")
		if f.source != tc.want || slices.ContainsFunc(env, func(v string) bool { return strings.Contains(v, "parent") }) || (tc.want != "") != slices.Contains(env, "AX_MANAGED_RUN_ID=child") {
			t.Fatalf("%s (%q) inherited an unsafe feed: %q", tc.format, tc.setting, env)
		}
	}
	// Spec.Env opt-out overrides process environment.
	t.Setenv("AX_AGENT_FEED", "1")
	f := nativeFeed{}
	env := f.prepare(Spec{Format: "omp", Env: []string{"AX_AGENT_FEED=0", "AX_AGENT_FEED_SOCKET=parent"}}, "child", "socket")
	if f.source != "" || slices.Contains(env, "AX_MANAGED_RUN_ID=child") || !slices.Contains(env, "AX_AGENT_FEED=0") {
		t.Fatalf("Spec.Env AX_AGENT_FEED=0 did not disable feed: source=%q env=%q", f.source, env)
	}
}

func TestAgentFeedRejectsLateInvalidAndChildUpdates(t *testing.T) {
	pid := os.Getpid()
	s := supervisor{info: Info{RunID: "run", PID: pid}, feed: nativeFeed{source: "pi"}}
	e := AgentEvent{Source: "pi", Seq: 10, At: time.Now().UnixMilli(), Phase: "working", Text: "first"}
	publish := func(pid int, run string, e AgentEvent) {
		s.handleFeed(nil, pid, request{Op: "publish", ID: identityA, RunID: run, Event: &e})
	}
	publish(pid, "run", e)
	if s.feed.last != e {
		t.Fatal("lost first event")
	}
	bad := e
	bad.Text = "wrong"
	publish(pid, "run", bad)
	bad.Seq--
	publish(pid, "run", bad)
	bad.Seq = 12
	publish(pid, "old", bad)
	publish(os.Getppid(), "run", bad)
	for _, mutate := range []func(*AgentEvent){
		func(e *AgentEvent) { e.Source = "omp" },
		func(e *AgentEvent) { e.Text = strings.Repeat("x", 16385) },
		func(e *AgentEvent) { e.Text = "\x1b[31m" },
		func(e *AgentEvent) { e.Phase = "unknown" },
		func(e *AgentEvent) { e.At -= 6000 },
		func(e *AgentEvent) { e.At += 60000 },
		func(e *AgentEvent) { e.Phase, e.Text, e.Error = "error", "", "secret" },
		func(e *AgentEvent) { e.Phase, e.Text, e.Tool = "tool", "", "bash --secret" },
	} {
		msg := bad
		mutate(&msg)
		publish(pid, "run", msg)
	}
	if s.feed.last != e {
		t.Fatalf("invalid or stale update replaced first: %+v", s.feed.last)
	}
	// Simulate a lost intermediate publication. An error must replace the
	// previous snapshot even while input and a slow feed lookup are active.
	s.control.Lock()
	s.feed.check.Lock()
	bad.Phase, bad.Text, bad.Error = "error", "", "rate"
	publish(pid, "run", bad)
	s.feed.check.Unlock()
	s.control.Unlock()
	if s.feed.last != bad {
		t.Fatal("lost terminal provider error during input")
	}
}

func TestAgentFeedStalledNativeLookupDoesNotOwnInput(t *testing.T) {
	spec := isolatedIdentity(t, "pi")
	pid := os.Getpid()
	path := axdir.StatePath("pi-tui", strconv.Itoa(pid))
	identityFile(t, path, identityA+"\t"+identityA)
	path += ".owner"
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	s := supervisor{spec: spec, info: Info{PID: pid, RunID: "run"}, feed: nativeFeed{source: "pi", id: identityA, last: AgentEvent{At: time.Now().UnixMilli()}}}
	done := make(chan struct{})
	go func() {
		s.handleFeed(nil, pid, request{Op: "feed", ID: identityA, RunID: "run"})
		close(done)
	}()
	// A nonblocking writer only succeeds once the reader has entered open.
	var fd int
	eventually(t, func() bool {
		var err error
		fd, err = unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK, 0)
		return err == nil
	})
	free := s.control.TryLock()
	if free {
		s.control.Unlock()
	}
	unix.Close(fd)
	<-done
	if !free {
		t.Fatal("stalled native evidence blocked keyboard input")
	}
}

func TestAgentFeedStalledPeerDeadline(t *testing.T) {
	isolate(t)
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	run := strings.Repeat("a", 32)
	l, err := net.Listen("unix", dir+"/"+run+".sock")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	start := time.Now()
	if _, ok := ReadAgentEvent(identityA, run); ok || time.Since(start) > time.Second {
		t.Fatal("unresponsive supervisor escaped the feed deadline")
	}
}

func runClaudeHookOwner(args []string) int {
	id := os.Getenv("AX_TEST_CLAUDE_ID")
	pid := os.Getpid()
	birth := live.ProcessStartedAt(pid)
	dir := filepath.Join(os.Getenv("HOME"), ".claude", "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return 1
	}
	entry := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"startedAt":%d}`, pid, id, birth.UnixMilli())
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), []byte(entry), 0600); err != nil {
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		return 1
	}
	baseEnv := append(os.Environ(), "AX_AGENT_FEED_PID="+strconv.Itoa(pid))
	fmt.Println("ready")
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "hook":
			if len(fields) != 3 {
				return 2
			}
			cmd := exec.Command(exe, "hookstate", fields[2])
			cmd.Env = append(slices.Clone(baseEnv), "AX_TEST_CLAUDE_HOOK=1", "AX_TEST_HOOK_ID="+fields[1])
			if err := cmd.Run(); err != nil {
				fmt.Printf("err:%v\n", err)
				continue
			}
			fmt.Println("done")
		case "badargv":
			if len(fields) != 3 {
				return 2
			}
			cmd := exec.Command(exe, "hookstate", fields[2], "extra")
			cmd.Env = append(slices.Clone(baseEnv), "AX_TEST_CLAUDE_HOOK_EXTRA=1", "AX_TEST_HOOK_ID="+fields[1])
			_ = cmd.Run()
			fmt.Println("done")
		case "badexe":
			if len(fields) != 3 {
				return 2
			}
			alt := filepath.Join(os.Getenv("HOME"), "alt-hook-bin")
			if _, err := os.Stat(alt); err != nil {
				if err := os.Link(exe, alt); err != nil {
					return 3
				}
			}
			cmd := exec.Command(alt, "hookstate", fields[2])
			cmd.Env = append(slices.Clone(baseEnv), "AX_TEST_CLAUDE_HOOK=1", "AX_TEST_HOOK_ID="+fields[1])
			_ = cmd.Run()
			fmt.Println("done")
		case "wrongrun":
			if len(fields) != 3 {
				return 2
			}
			cmd := exec.Command(exe, "hookstate", fields[2])
			env := make([]string, 0, len(baseEnv)+2)
			for _, kv := range baseEnv {
				if strings.HasPrefix(kv, "AX_MANAGED_RUN_ID=") || strings.HasPrefix(kv, "AX_AGENT_FEED_SOCKET=") {
					continue
				}
				env = append(env, kv)
			}
			// Point at the real socket path with a mismatched RunID (must be rejected pre-connect or by server).
			env = append(env, "AX_MANAGED_RUN_ID="+strings.Repeat("f", 32), "AX_AGENT_FEED_SOCKET="+os.Getenv("AX_AGENT_FEED_SOCKET"),
				"AX_TEST_CLAUDE_HOOK=1", "AX_TEST_HOOK_ID="+fields[1])
			cmd.Env = env
			_ = cmd.Run()
			fmt.Println("done")
		case "stale":
			if len(fields) != 4 {
				return 2
			}
			cmd := exec.Command(exe, "hookstate", fields[2])
			cmd.Env = append(slices.Clone(baseEnv), "AX_TEST_CLAUDE_STALE="+fields[3], "AX_TEST_HOOK_ID="+fields[1])
			if err := cmd.Run(); err != nil {
				fmt.Printf("err:%v\n", err)
				continue
			}
			fmt.Println("done")
		case "quit":
			return 0
		}
	}
	return 0
}

func runClaudeStaleHook(id, phase, mode string) int {
	run, path := os.Getenv("AX_MANAGED_RUN_ID"), os.Getenv("AX_AGENT_FEED_SOCKET")
	c, err := net.DialTimeout("unix", path, time.Second)
	if err != nil {
		return 1
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Second))
	now := time.Now()
	e := &AgentEvent{Source: "claude", Seq: now.UnixNano(), At: now.UnixMilli(), Phase: phase}
	switch mode {
	case "seq":
		e.Seq = 1
	case "at":
		e.At = now.Add(-10 * time.Second).UnixMilli()
	}
	if err := writeMessage(c, request{Op: "publish", ID: id, RunID: run, Event: e}); err != nil {
		return 2
	}
	// Stale authenticated events must close with EOF and 0 ack bytes.
	got, err := io.ReadAll(c)
	if err != nil || len(got) != 0 {
		return 3
	}
	return 0
}

func TestClaudeHookCompletionAuthCompatibilityAndStalls(t *testing.T) {
	t.Run("rapid short-lived hooks authenticate reliably and reject wrong IDs and publishers", func(t *testing.T) {
		home := t.TempDir()
		spec := isolate(t)
		spec.Harness, spec.Format, spec.ID = "claude", "claude", identityA
		spec.Dir = home
		spec.Argv = []string{os.Args[0], "claude-hook-owner"}
		spec.Env = append(os.Environ(), "HOME="+home, "CLAUDE_CONFIG_DIR=", "AX_AGENT_FEED=1", "AX_TEST_CLAUDE_ID="+identityA)
		t.Setenv("HOME", home)
		t.Setenv("CLAUDE_CONFIG_DIR", "")
		info := start(t, spec)
		c := open(t, info)
		until(t, c, "ready")

		runCmd := func(line string) {
			t.Helper()
			if err := Send(t.Context(), info.ID, info.RunID, line, true, false); err != nil {
				t.Fatalf("send %q: %v", line, err)
			}
			until(t, c, "done")
		}

		// Rapid back-to-back short-lived hook children exiting immediately after closeFeed().
		phases := []string{"working", "waiting", "idle", "working", "idle", "working", "waiting", "idle"}
		var lastSeq int64
		for i, phase := range phases {
			runCmd("hook " + identityA + " " + phase)
			e, ok := ReadAgentEvent(identityA, info.RunID)
			if !ok || e.Phase != phase || e.Source != "claude" || e.Seq <= lastSeq {
				t.Fatalf("iteration %d (%s): ReadAgentEvent = (%+v, %v), lastSeq=%d", i, phase, e, ok, lastSeq)
			}
			lastSeq = e.Seq
		}

		// Wrong publisher: extra argv element must be rejected.
		runCmd("badargv " + identityA + " working")
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Seq != lastSeq || e.Phase != "idle" {
			t.Fatalf("wrong argv overwrote feed: (%+v, %v)", e, ok)
		}

		// Wrong publisher: different executable path (hardlink) must be rejected.
		runCmd("badexe " + identityA + " working")
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Seq != lastSeq || e.Phase != "idle" {
			t.Fatalf("wrong executable path overwrote feed: (%+v, %v)", e, ok)
		}

		// Stale authenticated Claude hooks (old seq and expired timestamp) must close without ack and not overwrite feed.
		runCmd("stale " + identityA + " working seq")
		runCmd("stale " + identityA + " working at")
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Seq != lastSeq || e.Phase != "idle" {
			t.Fatalf("stale event overwrote feed: (%+v, %v)", e, ok)
		}

		// Wrong RunID: mismatched generation must be rejected and not overwrite feed.
		runCmd("wrongrun " + identityA + " working")
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Seq != lastSeq || e.Phase != "idle" {
			t.Fatalf("wrong run ID overwrote feed: (%+v, %v)", e, ok)
		}

		// Wrong publisher: unrelated process (this test process, not child of owner) must be rejected.
		dir, err := runtimeDir(false)
		if err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(dir, info.RunID+".sock")
		tStart := time.Now()
		if closeFeed := publishClaudeHook(sock, info.RunID, identityA, "working", 200*time.Millisecond); closeFeed != nil {
			closeFeed()
		}
		if time.Since(tStart) > 80*time.Millisecond {
			t.Fatalf("rejected publisher waited for timeout instead of EOF: %v", time.Since(tStart))
		}
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Seq != lastSeq || e.Phase != "idle" {
			t.Fatalf("non-child publisher overwrote feed: (%+v, %v)", e, ok)
		}

		// Mismatched RunID directly against the supervisor socket closes immediately without ack.
		tStart = time.Now()
		if closeFeed := publishClaudeHook(sock, strings.Repeat("f", 32), identityA, "working", 200*time.Millisecond); closeFeed != nil {
			closeFeed()
		}
		if time.Since(tStart) > 80*time.Millisecond {
			t.Fatalf("mismatched run ID waited for timeout instead of EOF: %v", time.Since(tStart))
		}
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Seq != lastSeq || e.Phase != "idle" {
			t.Fatalf("mismatched run ID overwrote feed: (%+v, %v)", e, ok)
		}

		// Wrong session ID: must never be readable for either the real or wrong ID.
		runCmd("hook " + identityB + " working")
		if e, ok := ReadAgentEvent(identityA, info.RunID); ok {
			t.Fatalf("real ID read event published for wrong ID: %+v", e)
		}
		if e, ok := ReadAgentEvent(identityB, info.RunID); ok {
			t.Fatalf("wrong ID read unverified event: %+v", e)
		}

		// Valid publish restores readability immediately.
		runCmd("hook " + identityA + " working")
		if e, ok := ReadAgentEvent(identityA, info.RunID); !ok || e.Phase != "working" {
			t.Fatalf("failed to recover after wrong-ID publish: (%+v, %v)", e, ok)
		}

		// Teardown: stopping the supervisor must make subsequent hook publishes exit immediately.
		if err := Stop(t.Context(), info.ID, info.RunID); err != nil {
			t.Fatal(err)
		}
		startAt := time.Now()
		if closeFeed := publishClaudeHook(sock, info.RunID, identityA, "idle", claudeHookTimeout); closeFeed != nil {
			closeFeed()
		}
		if time.Since(startAt) > 25*time.Millisecond {
			t.Fatalf("teardown publish stalled for %v", time.Since(startAt))
		}
	})

	t.Run("stalled socket and slow hooks stay strictly bounded without delaying hook work", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "ax-hook-stall-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		run := strings.Repeat("a", 32)
		sock := filepath.Join(dir, run+".sock")
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()

		// Listener never accepts: initial publish must not block before normal hook work,
		// and closeFeed must return near claudeHookTimeout without hanging.
		t0 := time.Now()
		closeFeed := publishClaudeHook(sock, run, identityA, "working", claudeHookTimeout)
		if closeFeed == nil {
			t.Fatal("expected non-nil closeFeed for stalled listener")
		}
		if time.Since(t0) > 10*time.Millisecond {
			t.Fatalf("initial publish blocked before hook work on stalled listener: %v", time.Since(t0))
		}
		closeFeed()
		if d := time.Since(t0); d < 25*time.Millisecond || d > 200*time.Millisecond {
			t.Fatalf("stalled socket cleanup duration = %v, want bounded ~%v", d, claudeHookTimeout)
		}
		// Calling closeFeed twice must be a safe no-op.
		closeFeed()

		// Slow hook: if hook work already exceeded the deadline, closeFeed adds ~0ms.
		closeSlow := publishClaudeHook(sock, run, identityA, "working", 20*time.Millisecond)
		if closeSlow == nil {
			t.Fatal("expected non-nil closeFeed for slow hook")
		}
		time.Sleep(35 * time.Millisecond)
		tClose := time.Now()
		closeSlow()
		if d := time.Since(tClose); d > 10*time.Millisecond {
			t.Fatalf("slow hook waited %v in closeFeed after deadline already elapsed", d)
		}
	})

	t.Run("legacy supervisor closing without ack frame completes immediately", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "ax-hook-legacy-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		run := strings.Repeat("b", 32)
		sock := filepath.Join(dir, run+".sock")
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()

		seen := make(chan request, 1)
		go func() {
			c, err := l.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			var req request
			if readMessage(c, &req) == nil {
				seen <- req
			}
		}()

		t0 := time.Now()
		closeFeed := publishClaudeHook(sock, run, identityA, "idle", 500*time.Millisecond)
		if closeFeed == nil {
			t.Fatal("expected non-nil closeFeed")
		}
		closeFeed()
		if d := time.Since(t0); d > 150*time.Millisecond {
			t.Fatalf("legacy EOF-only peer hit timeout: %v", d)
		}
		select {
		case req := <-seen:
			if req.Op != "publish" || req.ID != identityA || req.RunID != run || req.Event == nil || req.Event.Phase != "idle" {
				t.Fatalf("unexpected request: %+v", req)
			}
		case <-time.After(time.Second):
			t.Fatal("legacy peer did not receive publish request")
		}
	})

	t.Run("non-claude publish closes without writing ack bytes for Node compatibility", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "ax-hook-compat-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(dir)
		sock := filepath.Join(dir, "compat.sock")
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()

		pid := os.Getpid()
		s := supervisor{info: Info{RunID: strings.Repeat("c", 32), PID: pid}, feed: nativeFeed{source: "pi"}}
		accepted := make(chan struct{})
		go func() {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			defer c.Close()
			var req request
			if readMessage(c, &req) == nil {
				s.handleFeed(c, pid, req)
			}
			close(accepted)
		}()

		c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		e := &AgentEvent{Source: "pi", Seq: 1, At: time.Now().UnixMilli(), Phase: "working", Text: "hi"}
		if err := writeMessage(c, request{Op: "publish", ID: identityA, RunID: s.info.RunID, Event: e}); err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		replyBytes, err := io.ReadAll(c)
		<-accepted
		if err != nil || len(replyBytes) != 0 {
			t.Fatalf("non-claude publish wrote unexpected bytes: %q, err=%v", replyBytes, err)
		}
		if s.feed.last.Text != "hi" {
			t.Fatalf("pi publish was not recorded: %+v", s.feed.last)
		}
	})
}
