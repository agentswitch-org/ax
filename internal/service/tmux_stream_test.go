//go:build darwin || linux

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/creack/pty"
)

func TestTmuxStreamLiveGuard(t *testing.T) {
	home := t.TempDir()
	testcmd.OwnSupervisors(t)
	for _, k := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "PATH"} {
		t.Setenv(k, home)
	}
	for _, k := range []string{"AX_CONFIG", "AX_ORIGIN_TMUX_PANE", "AX_REX_ORIGIN", "TERM_PROGRAM", "TERN_PANE", "REX_BLOCK"} {
		t.Setenv(k, "")
	}
	ctx := t.Context()
	run, err := broker.Start(ctx, broker.Spec{ID: "stream-fixture", Harness: "fixture", Dir: home, Env: os.Environ(), Argv: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), run.ID, run.RunID) })
	// The shell execs a real isolated broker client. Even pane_pid, TTY and
	// start command stay identical when the managed owner arrives.
	start := func() (*os.File, int) {
		cmd := exec.Command("/bin/sh", "-c", `read -r line && exec "$@"`, "sh", os.Args[0], "__ax_view", run.ID, run.RunID)
		pt, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pt.Close(); cmd.Process.Kill(); cmd.Wait() })
		return pt, cmd.Process.Pid
	}
	pt, pid := start()
	_, other := start()
	sock := filepath.Join(home, "socket")
	t.Setenv("TMUX", sock+",42,1")
	t.Setenv("TMUX_PANE", "%1")
	loc := mux.Location{Instance: "42:100", SessionID: "$1", WindowID: "@5"}
	var rows, inventory string
	for n, root := range []int{pid, other} {
		inventory += fmt.Sprintf("42:100\t$1\tmain\t%%%d\twork\t1\t%d\t@5\t\tsh\t%s\t%d\t0\t/dev/fixture%d\t\t0\t%s\t\t1\tshell\t0\t\n", n+1, n, home, root, n, sock)
		rows += fmt.Sprintf("42:100\t$1\t@5\t%%%d\t%d\t/dev/fixture%d\t0\t0\t0\t0\t%s\n", n+1, root, n, sock)
	}
	t.Setenv("INVENTORY", inventory)
	if err := os.WriteFile(filepath.Join(home, "tmux"), []byte("#!/bin/sh\nprintf x >> \"$HOME/scans\"\nprintf %s \"$INVENTORY\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	orig := tmuxQueryRunner
	t.Cleanup(func() { tmuxQueryRunner = orig })
	live := rows
	scoped := 0
	tmuxQueryRunner = func(_ context.Context, _, socket string, args ...string) ([]byte, error) {
		if socket != sock || len(args) != 6 || !slices.Equal(args[:5], []string{"-u", "list-panes", "-t", "$1:@5", "-F"}) {
			t.Fatalf("not Location scoped: %s %v", socket, args)
		}
		if args[5] == tmuxStreamFormat {
			scoped++
			return []byte(live), nil
		}
		return []byte("$1\t@5\t%1\n$1\t@5\t%2\n"), nil
	}
	s := New(Options{Mux: mux.New("tmux"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil }})
	pane, err := s.ResolvePaneStream(ctx, loc, "%1")
	if err != nil {
		t.Fatal(err)
	}
	neighbor, err := s.ResolvePaneStream(ctx, loc, "%2")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.PlanLocationTerminalWithOptions(ctx, loc, "%2", TerminalOptions{})
	if err != nil {
		t.Fatal(err)
	}
	scans := func() int {
		b, err := os.ReadFile(filepath.Join(home, "scans"))
		if err != nil {
			t.Fatal(err)
		}
		return len(b)
	}
	before := scans()
	for range 32 {
		if err := pane.Check(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.CheckViewer(ctx, &plan); err != nil {
			t.Fatal(err)
		}
	}
	if delta := scans() - before; delta != 0 || scoped != 64 {
		t.Fatalf("64 events: %d full inventories, %d targeted checks", delta, scoped)
	}
	t.Logf("64 events: 0 full inventories, %d targeted checks", scoped)
	first, _, _ := strings.Cut(rows, "\n")
	for _, bad := range []string{"", rows + first, "garbage\n" + rows, strings.Replace(rows, sock, sock+"-new", 1),
		strings.Replace(rows, "42:100", "42:101", 1), strings.Replace(rows, "$1", "$2", 1), strings.Replace(rows, "@5", "@6", 1),
		strings.Replace(rows, "%1", "%9", 1), strings.Replace(rows, fmt.Sprint(pid), "0", 1), strings.Replace(rows, "fixture0", "other", 1),
		strings.Replace(rows, "\t0\t0\t0\t0\t", "\t0\t0\t0\t1\t", 1)} {
		live = bad
		if pane.Check(ctx) == nil || s.CheckViewer(ctx, &plan) == nil {
			t.Fatalf("accepted stale or malformed evidence: %q", bad)
		}
	}
	live = rows
	if _, err := pt.WriteString("join\r"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; {
		if info, ok := broker.Lookup(run.ID); ok && slices.Contains(info.Clients, pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture viewer did not join")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pane.Check(ctx) == nil || s.CheckViewer(ctx, &plan) == nil || neighbor.Check(ctx) != nil {
		t.Fatal("managed join must revoke its pane and the entire viewer but not the neighboring pane stream")
	}
}
