//go:build darwin || linux

package broker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/creack/pty"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func runNativeClientHelper(args []string) int {
	if len(args) != 2 {
		return 2
	}
	id, runID := args[0], args[1]
	nc, err := RegisterNativeClient(context.Background(), id, runID)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer nc.Close()

	st, err := term.MakeRaw(0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	restore := func() {
		if st != nil {
			_ = term.Restore(0, st)
		}
	}
	defer restore()

	_, _ = os.Stdout.WriteString("REGISTERED\r\n")

	// Poll stdin on the same goroutine that invokes broker.Attach so no
	// background stdin reader can race with Attach and steal Ctrl+].
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer wakeR.Close()
	defer wakeW.Close()
	wakeRFd := int32(wakeR.Fd())
	go func() {
		<-nc.Done()
		_, _ = wakeW.Write([]byte{1})
	}()

	fds := []unix.PollFd{
		{Fd: 0, Events: unix.POLLIN},
		{Fd: wakeRFd, Events: unix.POLLIN},
	}
	var b [1]byte
	for {
		n, pErr := unix.Poll(fds, 200)
		if pErr == unix.EINTR || (pErr == nil && n == 0) {
			continue
		}
		if pErr != nil {
			fmt.Fprintln(os.Stderr, pErr)
			return 1
		}
		if fds[1].Revents&unix.POLLIN != 0 {
			_, _ = os.Stdout.WriteString("SUPERVISOR_DONE\r\n")
			return 0
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return 0
		}
		if fds[0].Revents&(unix.POLLIN|unix.POLLHUP) == 0 {
			continue
		}
		nr, rErr := unix.Read(0, b[:])
		if rErr == unix.EINTR || rErr == unix.EAGAIN {
			continue
		}
		if rErr != nil || nr == 0 {
			return 0
		}
		switch b[0] {
		case 's':
			// Send with terminal origin attribution matching the registered client.
			if err := Send(WithTerminalOrigin(context.Background()), id, runID, "from-native", true, false); err != nil {
				fmt.Fprintf(os.Stderr, "send: %v\n", err)
				return 1
			}
			_, _ = os.Stdout.WriteString("SENT\r\n")
		case 't':
			// Simulate Ctrl+T: pause raw mode, run broker.Attach from the same PID, then return.
			restore()
			err := Attach(context.Background(), id, runID, nil)
			st, _ = term.MakeRaw(0)
			if err != nil {
				fmt.Fprintf(os.Stderr, "attach: %v\n", err)
				return 1
			}
			_, _ = os.Stdout.WriteString("RETURNED\r\n")
		case 'q':
			_ = nc.Close()
			_, _ = os.Stdout.WriteString("CLOSED\r\n")
			return 0
		}
	}
}

func launchNativeClient(t *testing.T, i Info, cols, rows uint16, env ...string) (*exec.Cmd, *os.File) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "native-client", i.ID, i.RunID)
	cmd.Env = shell.MergeEnv(os.Environ(), append([]string{
		"TERM=xterm-256color",
		"TERM_PROGRAM=tern",
		"TERN_PANE_SOCKET=/private/tern-test.sock",
		"TERN_PANE=7",
		"TERN_WINDOW_KEY=w7",
	}, env...), "TMUX", "TMUX_PANE", "STY", "ZELLIJ", "ZELLIJ_SESSION_NAME", "SSH_TTY", "REX_BLOCK", "HERDR_SOCKET_PATH", "ZELLIJ_PANE_ID", "HC_TERMINAL_ID")
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		master.Close()
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	return cmd, master
}

func TestNativeClientRegistrationIsolationDedupAndCleanup(t *testing.T) {
	for _, key := range []string{"HERDR_SOCKET_PATH", "ZELLIJ_PANE_ID", "HC_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	spec := isolate(t)
	i := start(t, spec)

	// Attach a standard headless PTY viewer to observe PTY output & size.
	ptyView := open(t, i)
	until(t, ptyView, "ready")

	// Non-TTY caller (Setsid with no controlling terminal), wrong ID/run,
	// and popup source must all be rejected.
	noTTY := exec.CommandContext(t.Context(), os.Args[0], "native-client", i.ID, i.RunID)
	noTTY.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if out, err := noTTY.CombinedOutput(); err == nil || !strings.Contains(string(out), "unverified terminal viewer") {
		t.Fatalf("non-TTY process was allowed to register: err=%v out=%q", err, out)
	}
	if nc, err := RegisterNativeClient(t.Context(), uuid.NewString(), i.RunID); err == nil {
		nc.Close()
		t.Fatal("wrong session ID was allowed to register")
	}
	dir, err := runtimeDir(false)
	if err != nil {
		t.Fatal(err)
	}
	if c, _, err := connectReply(t.Context(), dir, request{Op: "native_client", ID: i.ID, RunID: i.RunID, PopupSource: strings.Repeat("a", 64)}); err == nil {
		c.Close()
		t.Fatal("popup source was allowed on native_client")
	}

	// Launch a real foreground TTY native client on a tiny 35x10 terminal.
	// It must register in Clients, PhysicalViewers, and ClientRegistry WITHOUT
	// joining display.viewers or resizing the 80x24 shared PTY.
	cmd, tty := launchNativeClient(t, i, 35, 10)
	until(t, tty, "REGISTERED")
	pid := cmd.Process.Pid

	info, ok := Lookup(i.ID)
	if !ok || !slices.Equal(info.Clients, []int{pid}) {
		t.Fatalf("Lookup.Clients = %v (ok=%v), want [%d]", info.Clients, ok, pid)
	}
	phys, err := PhysicalViewers(t.Context())
	if err != nil || !slices.Equal(phys, []int{pid}) {
		t.Fatalf("PhysicalViewers = %v (%v), want [%d]", phys, err, pid)
	}

	reg := registryFor(t, i)
	if reg.ConnectedCount != 2 { // ptyView (local) + native Tern client
		t.Fatalf("ConnectedCount = %d, want 2: %+v", reg.ConnectedCount, reg)
	}
	visit := reg.LastVisit
	if visit == nil || visit.Kind != "tty" || visit.PID != pid || !strings.Contains(visit.Location, "/pane:7/window:w7") || strings.Contains(visit.Location, "tern-test.sock") {
		t.Fatalf("unexpected native client visit: %+v", visit)
	}
	var ternClient ClientRecord
	for _, c := range reg.Clients {
		if c.ID == visit.ID {
			ternClient = c
			break
		}
	}
	if ternClient.ID == "" || !ternClient.Connected {
		t.Fatalf("registered native client not marked connected: %+v", reg)
	}

	// Confirm the 35x10 native client NEVER resized the 80x24 shared PTY.
	if _, err := ptyView.Write([]byte("size\r")); err != nil {
		t.Fatal(err)
	}
	until(t, ptyView, "24 80")

	// Sending via WithTerminalOrigin attributes LastInteraction to the SAME Tern client.
	if _, err := tty.WriteString("s"); err != nil {
		t.Fatal(err)
	}
	until(t, tty, "SENT")
	until(t, ptyView, "<from-native>")
	afterSend := registryFor(t, i)
	if afterSend.ClientCount != reg.ClientCount {
		t.Fatalf("send created extra client record: before=%d after=%d (%+v)", reg.ClientCount, afterSend.ClientCount, afterSend.Clients)
	}
	if afterSend.LastInteraction == nil || afterSend.LastInteraction.ID != visit.ID || afterSend.LastInteraction.Type != "send" || afterSend.LastInteraction.PID != pid {
		t.Fatalf("unexpected LastInteraction: %+v", afterSend.LastInteraction)
	}

	// Simulate Ctrl+T: same PID temporarily attaches Op:"tty" while keeping registration open.
	// Clients and ConnectedCount must deduplicate cleanly without double-counting.
	if _, err := tty.WriteString("t"); err != nil {
		t.Fatal(err)
	}
	until(t, tty, "from-native")
	duringTerm, ok := Lookup(i.ID)
	if !ok || !slices.Equal(duringTerm.Clients, []int{pid}) {
		t.Fatalf("Ctrl+T duplicated PID in Clients: %v", duringTerm.Clients)
	}
	regDuring := registryFor(t, i)
	if regDuring.ConnectedCount != 2 {
		t.Fatalf("Ctrl+T double-counted ConnectedCount: %d (%+v)", regDuring.ConnectedCount, regDuring)
	}

	// Return from Ctrl+T with Ctrl+] — native client registration stays active.
	if _, err := tty.WriteString("\x1d"); err != nil {
		t.Fatal(err)
	}
	until(t, tty, "RETURNED")
	afterReturn, ok := Lookup(i.ID)
	if !ok || !slices.Equal(afterReturn.Clients, []int{pid}) {
		t.Fatalf("native client lost after Ctrl+T return: %v", afterReturn.Clients)
	}
	if regAfter := registryFor(t, i); regAfter.ConnectedCount != 2 {
		t.Fatalf("ConnectedCount after Ctrl+T return = %d, want 2", regAfter.ConnectedCount)
	}

	// Detach cleanly ('q') -> immediate cleanup of Clients, PhysicalViewers, ConnectedCount
	// while ptyView and harness remain completely uninterrupted.
	if _, err := tty.WriteString("q"); err != nil {
		t.Fatal(err)
	}
	drainViewer(t, cmd, tty, true)
	eventually(t, func() bool {
		cur, ok := Lookup(i.ID)
		phys, pErr := PhysicalViewers(t.Context())
		r := registryFor(t, i)
		return ok && len(cur.Clients) == 0 && pErr == nil && len(phys) == 0 && r.ConnectedCount == 1
	})

	// Harness and surviving PTY viewer still work normally.
	if _, err := ptyView.Write([]byte("still-alive\r")); err != nil {
		t.Fatal(err)
	}
	until(t, ptyView, "<still-alive>")
}

func TestNativeClientIdentitySwitchAndSupervisorStop(t *testing.T) {
	for _, key := range []string{"HERDR_SOCKET_PATH", "ZELLIJ_PANE_ID", "HC_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	spec := isolate(t)
	spec.Harness = "omp"
	i := start(t, spec)
	if err := live.StartOMP(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	report := func(id string) {
		t.Helper()
		if err := axdir.WriteFileAtomic(routePath(i.PID), []byte(i.ID+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	defer report(i.ID)

	// Start with provisional LaunchID (no native route yet -> identityPending).
	cmd, tty := launchNativeClient(t, i, 80, 24)
	until(t, tty, "REGISTERED")
	pid := cmd.Process.Pid
	beforeInfo, ok := Lookup(i.ID)
	if !ok || beforeInfo.NativeVerified || beforeInfo.Switched || !slices.Equal(beforeInfo.Clients, []int{pid}) {
		t.Fatalf("unexpected provisional info: %+v ok=%v", beforeInfo, ok)
	}

	// First verified native ID (initial provisional -> native rebind) must keep
	// the native client registered, connected, and un-switched.
	first := i
	first.ID = uuid.NewString()
	report(first.ID)
	firstInfo, ok := Lookup(first.ID)
	if !ok || firstInfo.Switched || !firstInfo.NativeVerified || firstInfo.LaunchID != i.ID || !slices.Equal(firstInfo.Clients, []int{pid}) {
		t.Fatalf("initial provisional->native rebind failed: %+v ok=%v", firstInfo, ok)
	}
	rFirst := registryFor(t, first)
	if rFirst.ConnectedCount != 1 || !slices.ContainsFunc(rFirst.Clients, func(c ClientRecord) bool {
		return c.Kind == "tty" && c.PID == pid && c.Connected
	}) {
		t.Fatalf("initial rebind lost native client in registry: %+v", rFirst)
	}

	// Identity gap must preserve PhysicalViewers.
	report("")
	if phys, err := PhysicalViewers(t.Context()); err != nil || !slices.Equal(phys, []int{pid}) {
		t.Fatalf("native client lost from PhysicalViewers during gap: %v (%v)", phys, err)
	}

	// Post-launch /new switch (second distinct verified native ID) must revoke
	// the old native client so the ended tab cannot hijack picker reuse.
	second := i
	second.ID = uuid.NewString()
	report(second.ID)
	secondInfo, ok := Lookup(second.ID)
	if !ok || !secondInfo.Switched || !secondInfo.NativeVerified || len(secondInfo.Clients) != 0 {
		t.Fatalf("/new switch left stale native client in Clients: %+v ok=%v", secondInfo, ok)
	}
	until(t, tty, "SUPERVISOR_DONE")
	drainViewer(t, cmd, tty, true)
	eventually(t, func() bool {
		phys, pErr := PhysicalViewers(t.Context())
		r := registryFor(t, second)
		return pErr == nil && len(phys) == 0 && r.ConnectedCount == 0
	})

	// Stopping supervisor also closes nc.Done() promptly on a freshly registered client.
	cmd2, tty2 := launchNativeClient(t, second, 80, 24)
	until(t, tty2, "REGISTERED")
	if err := Stop(t.Context(), second.ID, second.RunID); err != nil {
		t.Fatal(err)
	}
	until(t, tty2, "SUPERVISOR_DONE")
	drainViewer(t, cmd2, tty2, true)
}

func TestSendReadyAllowErrorRecovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := uuid.NewString()
	runID := strings.Repeat("a", 32)
	cmd, master, capPath := startRawBPChild(t, id)
	if err := unix.SetNonblock(int(master.Fd()), true); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = master.Close()
		t.Fatal(err)
	}
	sup := &supervisor{
		spec:    Spec{ID: id, Harness: "pi", Format: "pi"},
		cmd:     cmd,
		master:  master,
		exited:  make(chan struct{}),
		display: newDisplay(80, 24),
		feed:    nativeFeed{source: "pi"},
		claimed: id,
		info:    Info{ID: id, LaunchID: id, RunID: runID, Harness: "pi", Format: "pi", PID: cmd.Process.Pid},
	}
	drained := make(chan struct{})
	go func() {
		sup.readOutput()
		close(drained)
	}()
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		<-drained
		_ = master.Close()
		sup.display.vt.Close()
	}()
	eventually(t, func() bool {
		sup.control.Lock()
		defer sup.control.Unlock()
		return sup.readyStatus(sup.info).PTYReady()
	})

	setFeed := func(seq int64, phase, tool, errCode string) {
		sup.feed.mu.Lock()
		sup.feed.id = sup.info.ID
		sup.feed.last = AgentEvent{
			Source: "pi",
			Seq:    seq,
			At:     time.Now().UnixMilli(),
			Phase:  phase,
			Tool:   tool,
			Error:  errCode,
		}
		sup.feed.mu.Unlock()
	}

	// Busy/waiting phases MUST stay blocked even when AllowErrorRecovery=true.
	for idx, tc := range []struct{ phase, tool string }{
		{"working", ""},
		{"tool", "bash"},
		{"waiting", ""},
	} {
		setFeed(int64(idx+1), tc.phase, tc.tool, "")
		sup.control.Lock()
		_, err := sup.sendGuarded(sup.info, request{
			Op: "send_ready", ID: sup.info.ID, RunID: sup.info.RunID,
			Data: []byte("blocked"), Enter: true, AllowErrorRecovery: true, ExpectInputSeq: sup.inputSeq,
		})
		sup.control.Unlock()
		if !errors.Is(err, ErrNotReady) {
			t.Fatalf("phase=%s AllowErrorRecovery=true: err=%v, want ErrNotReady", tc.phase, err)
		}
	}

	// Error phase: default SendReady (AllowErrorRecovery=false) MUST stay blocked,
	// while AllowErrorRecovery=true succeeds once draft/seq guards pass.
	setFeed(10, "error", "", "rate")
	sup.control.Lock()
	_, defaultErr := sup.sendGuarded(sup.info, request{
		Op: "send_ready", ID: sup.info.ID, RunID: sup.info.RunID,
		Data: []byte("acp-blocked"), Enter: true, AllowErrorRecovery: false, ExpectInputSeq: sup.inputSeq,
	})
	sup.control.Unlock()
	if !errors.Is(defaultErr, ErrNotReady) {
		t.Fatalf("error phase default SendReady: err=%v, want ErrNotReady", defaultErr)
	}
	// Draft in PTY MUST still block AllowErrorRecovery=true.
	sup.control.Lock()
	sup.noteViewerWrite([]byte("unsent"))
	_, draftErr := sup.sendGuarded(sup.info, request{
		Op: "send_ready", ID: sup.info.ID, RunID: sup.info.RunID,
		Data: []byte("blocked-by-draft"), Enter: true, AllowErrorRecovery: true, ExpectInputSeq: sup.inputSeq,
	})
	sup.noteViewerWrite([]byte("\r"))
	seq, recoverErr := sup.sendGuarded(sup.info, request{
		Op: "send_ready", ID: sup.info.ID, RunID: sup.info.RunID,
		Data: []byte("retry-ok"), Enter: true, AllowErrorRecovery: true, ExpectInputSeq: sup.inputSeq,
	})
	sup.control.Unlock()
	if !errors.Is(draftErr, ErrNotReady) {
		t.Fatalf("error phase with draft: err=%v, want ErrNotReady", draftErr)
	}
	if recoverErr != nil || seq == 0 {
		t.Fatalf("error phase AllowErrorRecovery=true: seq=%d err=%v, want success", seq, recoverErr)
	}
	eventually(t, func() bool {
		return strings.Contains(string(readCapturedHex(t, capPath)), "retry-ok")
	})
}

func startRawBPChild(t *testing.T, id string) (*exec.Cmd, *os.File, string) {
	t.Helper()
	capPath := filepath.Join(t.TempDir(), "pty.hex")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "ready-harness", "raw-bp", capPath, id)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	return cmd, master, capPath
}
