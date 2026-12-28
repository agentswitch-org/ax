//go:build darwin || linux

package app

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

// Tern CLI fixture. The foreground processes have real start times and SSH
// argv, but are test binaries reading pipes, never network clients.
const ternSSHFixture = `#!/bin/sh
set -eu
[ "$2 $3 $4" = '--window win --json' ]
[ "$TERN_DAEMON_SOCKET" = "$HOME/tern.sock" ]
cd "$HOME"
case "$1" in
ls)
  printf '{"sessions":[{"id":1,"name":"work","shown":true,"tabs":[{"id":2,"name":"peer/chat","blocks":[{"id":3,"live":true,"title":"peer/chat"}]}'
  for f in pid-*; do
    [ -f "$f" ] || continue
    b=${f#pid-}
    title=ssh
    if [ -f "name-$b" ]; then IFS= read -r title < "name-$b"; fi
    printf ',{"id":%d,"name":"%s","blocks":[{"id":%d,"live":true,"title":"peer/chat"}]}' "$((b-1))" "$title" "$b"
  done
  echo ']}],"detached":[]}' ;;
process)
  pid=0
  if [ -f "pid-$5" ]; then read -r pid < "pid-$5"; fi
  if [ -s "starting-$5" ]; then : > "starting-$5"; pid=0; fi
  printf '{"pane":%s,"group":%s}\n' "$5" "$pid" ;;
new)
  [ "$5 $6 $7" = 'tab 1 --' ]
  shift 7
  read -r b pid < next
  [ ! -f "pid-$b" ]
  echo "$pid" > "pid-$b"
  printf 'new %s' "$b" >> actions
  printf ' [%s]' "$@" >> actions
  echo >> actions
  if [ "$1" = /usr/bin/env ]; then
    TERM=xterm-kitty "$@" >> actions
    echo starting > "starting-$b"
  fi
  printf '{"session":1,"tab":%d,"block":%d}\n' "$((b-1))" "$b" ;;
rename)
  [ "$#" = 6 ]
  printf '%s\n' "$6" > "name-$5"
  printf 'rename %s [%s]\n' "$5" "$6" >> actions
  printf '{"block":%s}\n' "$5" ;;
focus) echo "focus $5" >> actions; printf '{"block":%s}\n' "$5" ;;
*) echo "unexpected $*" >> actions; exit 1 ;;
esac
`

func TestTernSSHViewer(t *testing.T) {
	s := session.Session{Host: "peer", Details: session.Details{ID: "chat", Harness: "omp", Name: "RemoteDesign", Dir: "/remote/only"}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	if os.Getenv("AX_TEST_TERN_PICKER") == "1" {
		s.ObservedOnly = os.Getenv("AX_TEST_TERN_OBSERVED") == "1"
		cfg, err := config.Load()
		must(err)
		m := mux.NewForConfig(cfg)
		v := finder.View{Config: cfg, Sessions: []session.Session{s}, Meta: map[string]view.RowMeta{}}
		// Keep the injected remote list stable instead of refreshing it from
		// local panes. Enter still runs full discovery on the configured mux.
		must(finder.New(mux.New("none"), false).Pick(v, App{mux: m}.act))
		return
	}
	home := isolate(t)
	t.Chdir(home)
	ln, err := net.Listen("unix", "tern.sock")
	must(err)
	defer ln.Close()
	for _, k := range []string{"TMUX", "TMUX_PANE", "ZELLIJ", "HERDR_SOCKET", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID", "HC_TERMINAL_ID", "AX_ORIGIN_TERN_PANE", "AX_SESSION_ID", "SSH_TTY"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", home)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "win")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(home, "tern.sock"))
	t.Setenv("TERN_EXE", filepath.Join(home, "tern"))
	must(os.WriteFile(os.Getenv("TERN_EXE"), []byte(ternSSHFixture), 0700))
	must(os.WriteFile("ssh", []byte("#!/bin/sh\nprintf 'SSH TERM=%s\\n' \"$TERM\"\n"), 0700))
	configure := func(dest string) config.Config {
		t.Helper()
		writeAppCfg(t, fmt.Sprintf("offline=true\nauto_stores=false\nmux='tern'\n[[host]]\nname='peer'\ntransport='ssh %s'\nshell='posix'\n[[host]]\nname='alias'\ntransport='ssh box'\nshell='posix'\n", dest))
		cfg, err := config.Load()
		must(err)
		return cfg
	}
	cfg := configure("box")
	exe, err := os.Executable()
	must(err)
	prepare := func(block int, dest, id string) (int, func()) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), exe, "-t", dest, "env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'", "'"+id+"'", "'--args'", "''")
		cmd.Args[0] = "ssh"
		cmd.Env = append(os.Environ(), "AX_TEST_TERN_SSH=1")
		in, err := cmd.StdinPipe()
		must(err)
		must(cmd.Start())
		stop := func() {
			if cmd.ProcessState == nil {
				in.Close()
				cmd.Wait()
			}
		}
		t.Cleanup(stop)
		must(os.WriteFile("next", fmt.Appendf(nil, "%d %d\n", block, cmd.Process.Pid), 0600))
		return cmd.Process.Pid, stop
	}
	check := func(want string) {
		t.Helper()
		got, err := os.ReadFile("actions")
		must(err)
		if string(got) != want {
			t.Fatalf("Tern actions = %s, want %s", got, want)
		}
		must(os.Truncate("actions", 0))
	}
	launch := func(block int, dest, id, label string) string {
		return fmt.Sprintf("new %d [/usr/bin/env] [TERM=xterm-256color] [ssh] [-t] [%s] [env AX_ORIGIN_CLIENT=ssh:peer 'ax'] ['attach'] ['%s'] ['--args'] ['']\nSSH TERM=xterm-256color\nrename %d [%s]\nfocus %d\n", block, dest, id, block, label, block)
	}
	const title = "peer:only·omp · RemoteDesign"
	enter := func(observed bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestTernSSHViewer$")
		cmd.Env = append(os.Environ(), "AX_TEST_TERN_PICKER=1")
		if observed {
			cmd.Env = append(cmd.Env, "AX_TEST_TERN_OBSERVED=1")
		}
		tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 35, Cols: 140})
		must(err)
		defer tty.Close()
		var text strings.Builder
		buf := make([]byte, 8192)
		for !strings.Contains(view.StripANSI(text.String()), "help") {
			n, err := tty.Read(buf)
			text.Write(buf[:n])
			if err != nil {
				cmd.Wait()
				t.Fatalf("remote Session not visible: %v: %s", err, text.String())
			}
		}
		frame := view.StripANSI(text.String())
		if !strings.Contains(frame, s.Name) {
			t.Fatalf("missing remote Session: %s", frame)
		}
		keys := "\r"
		if strings.Contains(frame, "enter collapse group") {
			keys = "j\r"
		}
		_, err = tty.WriteString(keys)
		must(err)
		if observed {
			text.Reset()
			for !strings.Contains(view.StripANSI(text.String()), "journal") {
				n, err := tty.Read(buf)
				text.Write(buf[:n])
				if err != nil {
					cmd.Wait()
					t.Fatalf("Enter on observed peer did not stay in picker: %v: %s", err, text.String())
				}
			}
			_, err = tty.WriteString("\x03")
			must(err)
		}
		_, _ = io.Copy(&text, tty)
		if err := cmd.Wait(); err != nil {
			t.Fatalf("Enter: %v: %s", err, text.String())
		}
	}
	prepare(5, "box", s.ID)
	must(os.WriteFile("actions", nil, 0600))
	enter(true)
	check("")
	if !meta.OpenedAt("peer/chat").IsZero() {
		t.Fatal("rejected peer visit acknowledged activity")
	}
	enter(false)
	check(launch(5, "box", s.ID, title))
	must(os.WriteFile("name-5", []byte("My tab\n"), 0600))
	enter(false)
	check("focus 5\n")
	if meta.OpenedAt("peer/chat").IsZero() || !meta.OpenedAt("chat").IsZero() {
		t.Fatal("visit was not recorded under the exact remote key")
	}
	a := App{mux: mux.NewForConfig(cfg)}
	batch := service.OpenBatch{Config: cfg, Mux: a.mux, Sessions: []session.Session{s}}
	inv, err := batch.Inventory()
	must(err)
	if len(inv.LiveSessions) != 0 || len(inv.Panes) != 2 || inv.Panes[1].SessionID != "" {
		t.Fatalf("viewer adopted as a local Session: %+v", inv.Panes)
	}
	loc := inv.Panes[0].Location
	for _, pane := range []string{"", inv.Panes[1].ID} {
		if _, err := a.mux.(mux.AgentPlacer).PlaceAgent(loc, mux.AgentPlacement{Agent: "peer/chat", Endpoint: mux.RemoteEndpointTag(cfg.Hosts[0]), Pane: pane, Command: "ssh box"}); err == nil {
			t.Fatal("remote placement was allowed")
		}
	}
	empty := ""
	open := func(c config.Config, selected session.Session, h config.Host) error {
		return (App{mux: mux.NewForConfig(c)}).openSessionWindow(c, config.Harness{}, h, selected, session.Key(selected), &empty, true, loc)
	}
	// A remembered Location must not cause a split. Use the real all-mode
	// dispatcher without probing any other running desktop applications.
	all := cfg
	all.Mux = "all"
	must(open(all, s, cfg.Hosts[0]))
	check("focus 5\n")
	dual := cfg
	dual.Muxes = []string{"tern", "tmux"}
	must(open(dual, s, cfg.Hosts[0]))
	check("focus 5\n")
	if open(cfg, s, cfg.Hosts[1]) == nil {
		t.Fatal("accepted the wrong host despite identical transport")
	}
	alias := s
	alias.Host = "alias"
	prepare(7, "box", s.ID)
	must(open(all, alias, cfg.Hosts[1]))
	check(launch(7, "box", s.ID, "alias:only·omp · RemoteDesign"))
	must(open(all, alias, cfg.Hosts[1]))
	check("focus 7\n")
	other := s
	other.ID = "chat-longer"
	other.Name, other.Title = "", "Saved\nwork\x00item"
	prepare(9, "box", other.ID)
	must(open(cfg, other, cfg.Hosts[0]))
	check(launch(9, "box", other.ID, "peer:only·omp · Saved work item"))
	changed := configure("other")
	if open(cfg, s, cfg.Hosts[0]) == nil {
		t.Fatal("stale picker endpoint accepted")
	}
	check("")
	prepare(11, "other", s.ID)
	must(open(changed, s, changed.Hosts[0]))
	check(launch(11, "other", s.ID, title))
	cfg = configure("box")
	// Replacing the process in a live, identically titled block invalidates
	// the record even when its new argv is identical.
	must(os.WriteFile("name-5", []byte(title+"\n"), 0600))
	replacement, _ := prepare(13, "box", s.ID)
	must(os.WriteFile("pid-5", []byte(strconv.Itoa(replacement)+"\n"), 0600))
	prepare(13, "box", s.ID)
	must(open(cfg, s, cfg.Hosts[0]))
	check(launch(13, "box", s.ID, title))
	must(os.Remove("pid-13"))
	prepare(15, "box", s.ID)
	must(open(cfg, s, cfg.Hosts[0]))
	check(launch(15, "box", s.ID, title))
	must(os.RemoveAll(axdir.StatePath("tern-ssh")))
	_, exit := prepare(17, "box", s.ID)
	must(open(cfg, s, cfg.Hosts[0]))
	check(launch(17, "box", s.ID, title))
	// The same visible block with no reported group: refuse to guess while
	// its SSH process exists, but replace it once the process really exits.
	must(os.WriteFile("pid-17", []byte("0\n"), 0600))
	prepare(19, "box", s.ID)
	if open(all, s, cfg.Hosts[0]) == nil {
		t.Fatal("unreadable live foreground authorized a second viewer")
	}
	check("")
	exit()
	must(open(all, s, cfg.Hosts[0]))
	check(launch(19, "box", s.ID, title))
	must(open(cfg, s, cfg.Hosts[0]))
	check("focus 19\n")
	must(os.WriteFile("next", []byte("21 0\n"), 0600))
	must(a.mux.Open("", "", "omp --session local", "local", "", true))
	check("new 21 [/bin/sh] [-c] [omp --session local]\nfocus 21\n")
}
