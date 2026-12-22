//go:build darwin || linux

package service

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
)

const zLaunch = "40000000-0000-4000-8000-000000000001"
const zActive = "40000000-0000-4000-8000-000000000002"

// Only a private hard link to the test executable handles fixture commands.
// The server/child relationship, controlling PTY and birth checks are real.
func init() {
	if os.Getenv("AX_TEST_ZELLIJ_BIN") == "" || filepath.Base(os.Args[0]) != "zellij" || len(os.Args) < 2 {
		return
	}
	switch os.Args[1] {
	case "--server":
		cmd := exec.Command(os.Args[0], "writer")
		cmd.ExtraFiles = []*os.File{os.Stdout}
		master, err := pty.Start(cmd)
		if err != nil {
			panic(err)
		}
		_, _ = io.Copy(io.Discard, os.Stdin)
		master.Close()
		cmd.Process.Kill()
		cmd.Wait()
	case "writer":
		pid := os.Getpid()
		if err := live.StartOMP(zLaunch, pid); err != nil {
			panic(err)
		}
		mux.RecordZellijOMPLaunch()
		fmt.Fprintln(os.NewFile(3, "ready"), pid)
		_, _ = io.Copy(io.Discard, os.Stdin)
	case "events":
		if os.Getenv("ZELLIJ_SESSION_ID") != "abc123def456" {
			os.Exit(2)
		}
		fmt.Println(os.Getenv("AX_TEST_EVENTS"))
	case "--session":
		switch os.Args[4] {
		case "list-panes":
			fmt.Println(os.Getenv("AX_TEST_PANES"))
		case "new-pane":
			if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), "command"), []byte(os.Args[len(os.Args)-1]), 0600); err != nil {
				panic(err)
			}
			fmt.Println("terminal_9")
		default:
			os.Exit(3)
		}
	case "list-sessions":
		fmt.Println("fixture [Created 1s ago]")
	default:
		os.Exit(4)
	}
	os.Exit(0)
}

func TestZellijOMPView(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	must(err)
	exe, err := os.Executable()
	must(err)
	bin := filepath.Join(root, "zellij")
	must(os.Link(exe, bin))
	for _, key := range []string{"HOME", "PATH", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "ZELLIJ_SOCKET_DIR"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_TEST_ZELLIJ_BIN", bin)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("AX_CONFIG", filepath.Join(root, "fixture.toml"))
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
	t.Setenv("ZELLIJ_SESSION_ID", "abc123def456")
	t.Setenv("ZELLIJ_PANE_ID", "9")
	t.Setenv("AX_TEST_PANES", `[{"id":1,"tab_id":0,"is_focused":true,"pane_cwd":"/tmp"}]`)
	loc := mux.Location{SessionID: "fixture", Session: "fixture", WindowID: "0"}
	m := mux.New("zellij")
	stage := m.(interface {
		StagePane(mux.Location, string) error
	})
	must(stage.StagePane(loc, `exec 'ax' '__ax_omp_launch' '`+zLaunch+`'`))
	cmd, err := os.ReadFile(filepath.Join(root, "command"))
	must(err)
	mark, _, _ := strings.Cut(string(cmd), "; ")
	nonce := strings.TrimPrefix(mark, "export AX_ZELLIJ_OMP=")
	t.Setenv("AX_ZELLIJ_OMP", nonce)
	start := "/bin/sh -c " + string(cmd)
	server := exec.CommandContext(t.Context(), bin, "--server", filepath.Join(root, "abc123def456"))
	in, err := server.StdinPipe()
	must(err)
	out, err := server.StdoutPipe()
	must(err)
	server.Stderr = os.Stderr
	must(server.Start())
	t.Cleanup(func() { in.Close(); server.Wait() })
	var pid int
	_, err = fmt.Fscanln(out, &pid)
	must(err)
	// In stock Zellij the PTY already exists when new-pane returns.
	receipt := axdir.StatePath("omp-tui", "zellij", nonce)
	now := time.Now()
	must(os.Chtimes(receipt, now, now))
	activeFile := axdir.StatePath("omp-tui", strconv.Itoa(pid))
	report := func(id string) { must(os.WriteFile(activeFile, []byte(zLaunch+"\t"+id), 0600)) }
	report(zLaunch)
	for _, key := range []string{"ZELLIJ_SESSION_NAME", "ZELLIJ_SESSION_ID", "ZELLIJ_PANE_ID", "AX_ZELLIJ_OMP"} {
		t.Setenv(key, "")
	}
	quoted, _ := json.Marshal(start)
	row := fmt.Sprintf(`{"pane_id":"terminal_9","tab_id":0,"is_plugin":false,"is_suppressed":false,"exited":false,"terminal_command":%s}`, quoted)
	events := func(rows string) {
		t.Setenv("AX_TEST_EVENTS", `{"event":"initial_state","session_name":"fixture","panes":[`+rows+`]}`)
	}
	events(row)
	t.Setenv("AX_TEST_PANES", fmt.Sprintf(`[{"id":9,"tab_id":0,"title":"ax-session:%s","pane_cwd":%q,"pane_command":"omp","terminal_command":%s}]`, zLaunch, root, quoted))
	inv, err := m.(mux.Inspector).Inventory()
	must(err)
	if len(inv.Panes) != 1 {
		t.Fatalf("inventory: %+v", inv)
	}
	p := inv.Panes[0]
	indexed := []session.Session{}
	for _, id := range []string{zLaunch, zActive} {
		file := filepath.Join(root, id+".jsonl")
		must(os.WriteFile(file, []byte(`{"type":"session","id":"`+id+`"}`+"\n"), 0600))
		indexed = append(indexed, session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: root}, Format: "omp", File: file})
	}
	check := func(want string) {
		t.Helper()
		saved, _, ok := muxOMPSavedSession(t.Context(), mux.New("zellij"), p, indexed)
		if ok != (want != "") || saved.ID != want || p.PID != 0 || p.SessionVerified || p.SessionID != "" || mux.VerifiedOMP(p, want) {
			t.Fatalf("saved=%q ok=%v want=%q pane=%+v", saved.ID, ok, want, p)
		}
	}
	check(zLaunch)
	report(zActive)
	check(zActive)
	composite := mux.NewComposite([]string{"zellij", "tmux"})
	wrapped := p
	wrapped.Location.Instance, wrapped.ID = "zellij::", "zellij::"+p.ID
	if got := mux.ZellijOMPView(t.Context(), composite, wrapped); got != zActive {
		t.Fatalf("composite view = %q", got)
	}
	wrapped.ID = "tmux::" + p.ID
	if got := mux.ZellijOMPView(t.Context(), composite, wrapped); got != "" {
		t.Fatalf("foreign pane = %q", got)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "zellij", nil
	svc := New(Options{Mux: m, LocalOnly: true, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return indexed }})
	snap, err := svc.Snapshot(t.Context(), ListOptions{State: "live"})
	must(err)
	if len(snap.Sessions) != 1 || snap.Sessions[0].ID != zActive || snap.Sessions[0].LocationKey != loc.Key() || snap.Sessions[0].PaneID != p.ID {
		t.Fatalf("restart: %+v", snap.Sessions)
	}
	for _, bad := range []string{"", row + "," + row, row + "," + strings.Replace(row, "terminal_9", "terminal_8", 1), strings.Replace(row, "terminal_9", "terminal_8", 1), strings.Replace(row, `"tab_id":0`, `"tab_id":2`, 1), strings.Replace(row, nonce, zActive, 1), strings.Replace(row, `"is_suppressed":false`, `"is_suppressed":true`, 1), strings.Replace(row, `"exited":false`, `"exited":true`, 1)} {
		events(bad)
		check("")
	}
	events(row)
	indexed = append(indexed, indexed[1])
	check("")
	indexed = indexed[:2]
	old := time.Now().Add(-time.Minute)
	must(os.Chtimes(receipt, old, old))
	check("")
	must(os.Chtimes(receipt, now, now))
	must(os.Chtimes(activeFile, old, old))
	check("")
	report(zActive)
	if err := live.StartOMP(zLaunch, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	collision := axdir.StatePath("omp-tui", strconv.Itoa(os.Getpid()))
	must(os.WriteFile(collision, []byte(zLaunch+"\t"+zActive), 0600))
	check("")
	must(os.Remove(collision))
	check(zActive)
	must(os.WriteFile(activeFile+".owner", []byte(zLaunch+"\tdirect:reused"), 0600))
	check("")
}
