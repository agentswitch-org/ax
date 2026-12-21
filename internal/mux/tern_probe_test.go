//go:build !windows

package mux

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

// Use colliding IDs in two window namespaces. The CLI client is not an
// additional window, and even the primary window must receive --window ”.
const ternFixture = `#!/bin/sh
set -eu
[ "$TERN_PANE_SOCKET" = "$FIXTURE_SOCKET" ] && [ "$TERN_DAEMON_SOCKET" = "$FIXTURE_SOCKET" ] || exit 11
if [ "$1" = inspect ]; then
  [ "$2" = --json ] || exit 12
  printf '{"clients":[{"kind":"cli","window":""},%s]}\n' "$FIXTURE_WINDOWS"
  exit
fi
[ "$2" = --window ] || exit 13
w=$3
case "$w" in '') name=ax:main; pid=411;; 2) name=ax:other; pid=412;; *) exit 14;; esac
if [ "$1" = capture ]; then printf 'window=%s block=%s' "$w" "$4"; exit; fi
[ "$4" = --json ] || exit 15
case "$1" in
  ls) printf '{"sessions":[{"id":1,"name":"%s","shown":true,"tabs":[{"id":2,"name":"dev","number":1,"blocks":[{"id":3,"live":true,"focused":true}]}]}],"detached":[]}\n' "$name";;
  process) printf '{"pane":%s,"group":%s}\n' "$5" "$pid";;
  focus|rename|close) printf '%s:%s:%s\n' "$w" "$1" "$5" >> "$HOME/actions"; printf '{"block":%s}\n' "$5";;
  kill) printf '%s:kill:%s\n' "$w" "$6" >> "$HOME/actions"; printf '{"session":%s}\n' "$6";;
  *) exit 16;;
esac
`

func isolatedTern(t *testing.T) string {
	t.Helper()
	clearMuxHost(t)
	root, err := os.MkdirTemp("/tmp", "ax-tern-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, k := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "TERN_CONFIG_DIR"} {
		t.Setenv(k, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("TERN_EXE", "relative")
	exe := filepath.Join(root, ".local", "bin", "tern")
	if err := os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte(ternFixture), 0700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(root, "daemon.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	t.Setenv("FIXTURE_SOCKET", sock)
	t.Setenv("FIXTURE_WINDOWS", `{"kind":"window","window":"2"},{"kind":"window","window":""}`)
	old := processArgvFn
	t.Cleanup(func() { processArgvFn = old })
	processArgvFn = func(pid int) []string {
		if pid == 411 {
			return []string{"tmux", "attach"}
		}
		return []string{"sh"}
	}
	return root
}

func TestTernProbeLaunchd(t *testing.T) {
	root := isolatedTern(t)
	if New("tern").Active() || ternCaller() {
		t.Fatal("strict caller detection accepted a service")
	}
	cfg := config.Config{Mux: "tern"}
	m := ProbeForInventory(NewForConfig(cfg), cfg)
	if !m.Active() || !slices.Equal(ActiveMembers(m, cfg), []string{"tern"}) {
		t.Fatalf("headless backend = %T", m)
	}
	sock := os.Getenv("FIXTURE_SOCKET")
	t.Setenv("TERN_CONFIG_DIR", filepath.Join(root, "missing"))
	if probeBackend("tern").Active() || !m.Active() {
		t.Fatal("probe ignored the isolated config directory or cache lifetime")
	}
	for _, key := range []string{"TERN_DAEMON_SOCKET", "TERN_PANE_SOCKET"} {
		t.Setenv(key, filepath.Join(root, ".local", "bin", "tern"))
		if probeBackend("tern").Active() {
			t.Fatal("regular file accepted as daemon socket")
		}
		t.Setenv(key, sock)
		if !probeBackend("tern").Active() {
			t.Fatalf("did not discover %s", key)
		}
		t.Setenv(key, "")
	}
	if runtime.GOOS == "darwin" {
		dir := filepath.Join(root, "Library", "Application Support", "Tern")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(sock, filepath.Join(dir, "daemon.sock")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("TERN_CONFIG_DIR", "")
		if !probeBackend("tern").Active() {
			t.Fatal("did not probe macOS default")
		}
	}
}

func TestTernProbeWindowIdentity(t *testing.T) {
	root := isolatedTern(t)
	p := &probedTern{}
	inv, err := p.Inventory()
	if err != nil || len(inv.Panes) != 2 || len(inv.Windows) != 4 || inv.OriginPane != "" || !inv.Complete {
		t.Fatalf("inventory: %+v, %v", inv, err)
	}
	for _, pane := range inv.Panes {
		loc := pane.Location
		key := map[string]string{"ax:main": "", "ax:other": "2"}[loc.Session]
		if got, err := p.ReadScreen(pane.ID); err != nil || got != "window="+key+" block=3" {
			t.Fatalf("capture: %q, %v", got, err)
		}
		if got, err := p.FocusLocation(loc); err != nil || got != pane.ID {
			t.Fatalf("focus: %q, %v", got, err)
		}
		for _, verb := range []string{"rename", "close"} {
			if err := ChangeLocation(p, loc, verb, "new", Location{}); err != nil {
				t.Fatal(err)
			}
		}
		if p.Send(pane.ID, "not an agent", true) == nil || p.Interrupt(pane.ID) == nil || p.CloseWindow(pane.ID) == nil {
			t.Fatal("unidentified foreground accepted Session input")
		}
	}
	if log, err := os.ReadFile(filepath.Join(root, "actions")); err != nil || string(log) != "2:focus:3\n2:rename:3\n2:close:3\n:focus:3\n:rename:3\n:close:3\n" {
		t.Fatalf("unexpected actions: %q, %v", log, err)
	}
	t.Setenv("FIXTURE_WINDOWS", `{"kind":"window","window":""}`)
	if err := p.Focus(inv.Panes[0].ID); err == nil {
		t.Fatal("followed recycled block ID in primary window")
	}
	t.Setenv("FIXTURE_WINDOWS", `{"kind":"window"}`)
	if _, err := p.Inventory(); err == nil {
		t.Fatal("missing key treated as empty key")
	}
}

func TestTernProbedCompositeHidesViewer(t *testing.T) {
	root := isolatedTern(t)
	const tmuxCLI = `#!/bin/sh
case "$*" in
  *list-sessions*) echo '$1';;
  *list-clients*) printf '100:200\t@4\t%%5\t1\tax-tern-linked\t411\n';;
  *list-panes*) printf '100:200\t$1\tdev\t%%5\twork\t0\t0\t@4\t\tsh\t/\t99\t0\t\t\t\t%s/s\n' "$HOME";;
  *) exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "tmux"), []byte(tmuxCLI), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root)
	m := NewComposite([]string{"tern", "tmux"})
	if got := ActiveMembers(m, config.Config{}); !slices.Equal(got, []string{"tern", "tmux"}) {
		t.Fatalf("active muxes: %v", got)
	}
	inv, err := m.(Inspector).Inventory()
	if err != nil || len(inv.viewerPanes) != 1 || inv.viewerPanes[0].PID != 411 || len(inv.Panes) != 2 {
		t.Fatalf("viewer deduplication: %+v, %v", inv, err)
	}
	for _, rec := range inv.Windows {
		if rec.Session == "ax:main" {
			t.Fatal("viewer or its empty parent leaked into Locations")
		}
	}
	for _, pane := range inv.Panes {
		if strings.HasPrefix(pane.ID, "tern::") {
			if got, err := m.(ScreenReader).ReadScreen(pane.ID); err != nil || got != "window=2 block=3" {
				t.Fatalf("composite capture: %q, %v", got, err)
			}
		}
	}
}
