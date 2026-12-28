//go:build darwin || linux

package mux

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/creack/pty"
)

func TestManagedPopupMatch(t *testing.T) {
	// Two shells with identical commands in independent terminals. The
	// connection under each shell has the same TTY as that shell, not the
	// harness's PTY or the other shell's.
	terminal := func() (int, int) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", `sh -c 'echo $$; read line'`+"\nexit $?")
		f, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.WriteString("done\n")
			_ = f.Close()
			_ = cmd.Wait()
		})
		line, err := bufio.NewReader(f).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		child, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || child == cmd.Process.Pid {
			t.Fatalf("expected shell child, got %q", line)
		}
		return cmd.Process.Pid, child
	}
	root, viewer := terminal()
	other, foreign := terminal()
	visit := popupVisit{owner: broker.Info{RunID: "current", Clients: []int{foreign, viewer}}}
	if got := visit.match(root); got != viewer {
		t.Fatalf("shell connection = %d, want %d", got, viewer)
	}
	visit.owner.Clients = []int{viewer}
	if got := visit.match(other); got != 0 {
		t.Fatalf("matched unrelated terminal: %d", got)
	}
	visit.owner.Clients = []int{root, viewer}
	if got := visit.match(root); got != -1 {
		t.Fatalf("ambiguous foreground matched %d", got)
	}
}

func TestManagedSSHPopupSwitch(t *testing.T) {
	cmd := exec.Command("/bin/cat")
	tty, err := pty.Start(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { tty.Close(); cmd.Wait() }()
	pid := cmd.Process.Pid
	previous := processArgvFn
	defer func() { processArgvFn = previous }()
	var argv []string
	processArgvFn = func(int) []string { return argv }

	// Keep the transport's original A command while the peer reports this
	// connection on B and a different connection still on A.
	current := map[string]string{}
	visit := func(host, id string) *popupVisit {
		t.Helper()
		h := config.Host{Name: host, Transport: "ssh fixture", Shell: "posix"}
		v, err := managedPopupCommand(id, strings.Repeat(id, 32), h, func() (map[string]bool, error) {
			sources := make(map[string]bool)
			for source, active := range current {
				sources[source] = active == id
			}
			return sources, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	a, other := visit("peer", "a"), visit("peer", "a")
	argv = a.argv
	current[a.source], current[other.source] = "a", "a"
	if err := a.waitClient(pid); err != nil {
		t.Fatal(err)
	}
	matching := visit("peer", "a")
	if matching.match(pid) != pid || matching.confirm(pid, pid) != nil {
		t.Fatal("matching popup was not reusable")
	}
	current[a.source] = "b"
	if matching.confirm(pid, pid) == nil {
		t.Fatal("confirmed a switch during focus")
	}
	stale, switched := visit("peer", "a"), visit("peer", "b")
	if stale.match(pid) != 0 || stale.checkCreation() != nil {
		t.Fatal("stale A argv prevented visiting A separately")
	}
	if switched.match(pid) != pid || switched.confirm(pid, pid) != nil {
		t.Fatal("would create a duplicate B viewer")
	}
	if visit("alias", "b").match(pid) != 0 {
		t.Fatal("another alias with the same transport claimed the connection")
	}
	current[a.source] = "a"
	if stale.checkCreation() == nil {
		t.Fatal("concurrent switch would create a duplicate A")
	}
	argv = other.argv
	if matching.confirm(pid, pid) == nil {
		t.Fatal("accepted a replacement connection to the same run")
	}
	argv = a.argv[:len(a.argv)-1]
	if visit("peer", "a").match(pid) != -1 {
		t.Fatal("legacy SSH command proved a binding")
	}
	argv = a.argv
	delete(current, a.source)
	if visit("peer", "a").match(pid) != -1 {
		t.Fatal("unproved viewer permitted focus or duplicate creation")
	}
}

func TestPopupDelayedExec(t *testing.T) {
	// The native block is already visible, but exec cannot happen until
	// the second process query. No sleep or scheduling assumption.
	start := func() (*exec.Cmd, *os.File) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", `echo ready; read line; exec /bin/cat`)
		tty, err := pty.Start(cmd)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			tty.Close()
			if cmd.ProcessState == nil {
				cmd.Wait()
			}
		})
		if _, err := bufio.NewReader(tty).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		return cmd, tty
	}
	cmd, tty := start()
	pid := cmd.Process.Pid
	argv := []string{"/bin/cat"}
	queries := 0
	got := waitPopupExec(argv, func() (int, int) {
		queries++
		if queries == 2 {
			if _, err := tty.WriteString("exec\n"); err != nil {
				t.Fatal(err)
			}
		}
		return pid, pid
	})
	if got != pid {
		t.Fatalf("delayed exec did not keep original child: %d, want %d", got, pid)
	}
	for _, change := range []string{"exit", "replacement", "foreground"} {
		t.Run(change, func(t *testing.T) {
			other, f := start()
			root := other.Process.Pid
			calls := 0
			got := waitPopupExec(argv, func() (int, int) {
				calls++
				if calls == 1 {
					return root, root
				}
				switch change {
				case "exit":
					f.Close()
					other.Wait()
					return root, root
				case "replacement":
					return pid, pid
				default:
					return root, pid
				}
			})
			if got != 0 || calls != 2 {
				t.Fatalf("followed %s: pid %d, probes %d", change, got, calls)
			}
		})
	}
}
