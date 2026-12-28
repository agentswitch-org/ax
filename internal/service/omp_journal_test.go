//go:build darwin || linux

package service

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
)

// The fake CLIs return only fixture state. The foreground group, executable,
// birth token, open descriptors, file inodes and header reads are real.
func TestNativeOMPJournal(t *testing.T) {
	if os.Getenv("AX_NATIVE_JOURNAL_CHILD") == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	for _, key := range []string{"HOME", "PATH", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("HC_SOCKET", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("HC_TERMINAL_ID", "")
	t.Setenv("TMUX", "fixture,42,1")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("AX_ORIGIN_TMUX_PANE", "")
	exe, err := os.Executable()
	must(err)
	bin := filepath.Join(root, ".local", "bin", "omp")
	must(os.MkdirAll(filepath.Dir(bin), 0700))
	must(os.Link(exe, bin))
	const id = "30000000-0000-4000-8000-000000000001"
	const other = "30000000-0000-4000-8000-000000000002"
	file := filepath.Join(root, "renamed.jsonl")
	data := []byte(`{"type":"title"}` + "\n" + `{"type":"session","version":3,"id":"` + id + `"}` + "\n")
	must(os.WriteFile(file, data, 0600))
	indexed := []session.Session{{Details: session.Details{ID: id, Harness: "omp", Dir: root}, Format: "omp", File: file}}
	start := func(count int) (int, string) {
		t.Helper()
		master, slave, err := pty.Open()
		must(err)
		defer slave.Close()
		cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestNativeOMPJournal$")
		cmd.Env = append(os.Environ(), "AX_NATIVE_JOURNAL_CHILD=1")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
		for range count {
			f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
			must(err)
			defer f.Close()
			cmd.ExtraFiles = append(cmd.ExtraFiles, f)
		}
		must(cmd.Start())
		t.Cleanup(func() {
			master.Close()
			cmd.Process.Kill()
			cmd.Wait()
		})
		return cmd.Process.Pid, slave.Name()
	}
	pid, tty := start(1)
	t.Setenv("FG", strconv.Itoa(pid))
	t.Setenv("PTY", tty)
	t.Setenv("TAB", "tab1")
	t.Setenv("TERM_ID", "t4")
	for name, script := range map[string]string{
		"herdr-app": `printf '{"spaces":[{"id":"space","tabs":[{"id":"%s","terminals":[{"terminal":"%s"}]}]}]}' "$TAB" "$TERM_ID"`,
		"hc": `read -r req
case "$req" in
  *hello*) echo '{"id":1,"result":{"generation":1,"core":{"id":"core"}}}';;
  *terminal.get*) printf '{"id":1,"result":{"address":"%s","state":"live","foreground":{"pid":%s}}}' "$TERM_ID" "$FG";;
  *terminal.list*) printf '{"id":1,"result":{"terminals":[{"address":"%s","state":"live","cwd":"%s","labels":{"herdr.space":"space","herdr.tab":"%s"},"foreground":{"pid":%s,"name":"19.8.9"}}]}}' "$TERM_ID" "$HOME" "$TAB" "$FG";;
  *) exit 1;;
esac`,
		"tmux": `case "$*" in
  *pane_current_command*) printf '42:10\t$1\twindow\t%%2\twork\t0\t0\t@3\t\tomp\t%s\t%s\t0\t%s\t\n' "$HOME" "$FG" "$PTY";;
  *list-panes*) printf '42:10\t$1\t@3\t%%2\t%s\t%s\t0\t0\n' "$FG" "$PTY";;
  *) exit 1;;
esac`,
		"ps": `printf '%s %s %s omp\n' "$FG" "$FG" "$FG"`,
	} {
		must(os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700))
	}
	ctx := t.Context()
	desktop := mux.New("herdr-app")
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "herdr-app", nil
	pre, _ := start(0)
	t.Setenv("FG", strconv.Itoa(pre))
	empty := New(Options{Mux: desktop, LocalOnly: true, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return nil }})
	snapshot, err := empty.Snapshot(ctx, ListOptions{State: "live", ExcludeNonAgent: true})
	must(err)
	if len(snapshot.Sessions) != 1 || !adopt.IsNativeID(snapshot.Sessions[0].Key) || snapshot.Sessions[0].Harness != "omp" || snapshot.Sessions[0].viewPaneID != "" || len(snapshot.Sessions[0].LocationKeys) != 0 {
		t.Fatalf("versioned foreground before first save: %+v", snapshot.Sessions)
	}
	t.Setenv("FG", strconv.Itoa(pid))
	svc := New(Options{Mux: desktop, LocalOnly: true, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return indexed }})
	for _, terminal := range []string{"t4", "t9"} {
		t.Setenv("TERM_ID", terminal)
		snap, err := svc.Snapshot(ctx, ListOptions{State: "live"})
		must(err)
		if len(snap.Sessions) != 1 || snap.Sessions[0].Key != id || snap.Sessions[0].PaneID != terminal || !adopt.IsNativeID(snap.Sessions[0].viewPaneID) {
			t.Fatalf("restored Desktop Session: %+v", snap.Sessions)
		}
	}
	getPane := func(m mux.Multiplexer) mux.Pane {
		t.Helper()
		inv, err := m.(mux.Inspector).Inventory()
		must(err)
		if len(inv.Panes) != 1 {
			t.Fatalf("unexpected fixture inventory: %+v", inv.Panes)
		}
		return inv.Panes[0]
	}
	p := getPane(desktop)
	if p.SessionVerified || p.SessionID != "" || p.Agent != "" {
		t.Fatalf("snapshot changed native ownership: %+v", p)
	}
	check := func(m mux.Multiplexer, pane mux.Pane, want bool) {
		t.Helper()
		saved, working, ok := muxOMPSavedSession(ctx, m, pane, indexed)
		if ok != want || working || ok && (saved.ID != id || saved.File != file) {
			t.Fatalf("%T: got %q working=%t ok=%t, want match=%t", m, saved.ID, working, ok, want)
		}
	}
	tmux := mux.New("tmux")
	tp := getPane(tmux)
	check(tmux, tp, true)
	composite := mux.NewComposite([]string{"tmux", "herdr-app"})
	inv, err := composite.(mux.Inspector).Inventory()
	must(err)
	classifyNativeOMP(ctx, "composite", inv.Panes)
	_, _, observed, err := adopt.DiscoverWithInventory(composite, indexed, cfg.HarnessNames(), &inv, nil)
	must(err)
	if len(observed.LiveSessions) != 2 {
		t.Fatalf("expected two native handles: %+v", observed.LiveSessions)
	}
	for _, pane := range observed.LiveSessions {
		check(composite, pane, true)
	}
	if views := ObserveOMPViews(ctx, composite, observed, indexed); len(views) != 0 {
		t.Fatalf("duplicate writer selected a mux: %+v", views)
	}
	t.Setenv("PTY", "/dev/null")
	check(tmux, tp, false)
	check(tmux, getPane(tmux), false)
	t.Setenv("PTY", tty)
	check(desktop, p, true)
	t.Setenv("TAB", "tab2")
	check(desktop, p, false)
	t.Setenv("TAB", "tab1")
	second, _ := start(2)
	t.Setenv("FG", strconv.Itoa(second))
	check(desktop, p, false)
	check(desktop, getPane(desktop), false)
	t.Setenv("FG", strconv.Itoa(pid))
	indexed[0].ID = other
	check(desktop, p, false)
	indexed[0].ID = id
	must(os.Rename(file, file+".old"))
	must(os.WriteFile(file, data, 0600))
	check(desktop, p, false)
	must(os.Rename(file+".old", file))
	check(desktop, p, true)
	// A process-start-verified active route supersedes even an exact writer.
	route := filepath.Join(axdir.State("omp-tui"), fmt.Sprint(pid))
	must(live.StartOMP(other, pid))
	must(os.WriteFile(route, []byte(other+"\t"+other), 0600))
	check(desktop, p, false)
}
