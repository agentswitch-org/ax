package app

import (
	"context"
	"encoding/json"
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

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/muxkeys"
	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/creack/pty"
)

// Only Tern's transport is simulated. The foreground group, journal writer,
// index, CLI report and picker terminal use real, isolated processes and files.
func TestRestoredTernPickerAndList(t *testing.T) {
	switch os.Getenv("AX_TEST_TERN_ROLE") {
	case "writer":
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	case "rex-picker":
		m := mux.NewForConfig(loadConfig())
		defer muxkeys.RestoreRexOrigin()
		App{mux: m, find: finder.New(m, false)}.Pick()
		return
	case "picker":
		m := mux.New("tern")
		App{mux: m, find: finder.New(m, false)}.Pick()
		return
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var rex string
	if os.Getenv("AX_TEST_REX") == "1" {
		var err error
		rex, err = rexcli.LookPath()
		must(err)
	}
	root, err := os.MkdirTemp("/private/tmp", "ax-picker-")
	must(err)
	defer os.RemoveAll(root)
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "PATH"} {
		t.Setenv(key, root)
	}
	for _, key := range []string{"AX_ORIGIN_TERN_PANE", "AX_SESSION_ID", "TERN_WINDOW_KEY", "TMUX", "TMUX_PANE", "OMP_PROFILE", "PI_PROFILE"} {
		t.Setenv(key, "")
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte("offline=true\nauto_stores=false\nmux='tern'\ncolumns=['spin','name','status','updated','model']\n"), 0600))
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "d.sock"))
	ln, err := net.Listen("unix", os.Getenv("TERN_PANE_SOCKET"))
	must(err)
	defer ln.Close()
	must(os.WriteFile(os.Getenv("TERN_EXE"), []byte(`#!/bin/sh
set -eu
[ "$TERN_DAEMON_SOCKET" = "$HOME/d.sock" ] || exit 1
case "$1" in
  ls) printf '{"sessions":[{"id":1,"name":"Project","tabs":[{"id":2,"name":"Review","blocks":[{"id":3,"live":true,"cwd":"%s"}]}]}],"detached":[]}\n' "$HOME";;
  process) printf '{"pane":3,"group":%s,"foreground":{"pid":%s}}\n' "$FG" "$FG";;
  inspect) working=true; [ ! -f "$HOME/idle" ] || working=false
    [ ! -f "$HOME/switched" ] || REPORT="$REPORT.switched"
    printf '{"clients":[],"panes":[{"pane":3,"working":%s,"omp_session_file":"%s"}]}\n' "$working" "$REPORT";;
  focus) [ "$5" = 3 ]; echo 3 >> "$HOME/focused"; echo '{"block":3}';;
  *) echo "$1" >> "$HOME/unexpected"; exit 1;;
esac
`), 0700))
	const id = "30000000-0000-4000-8000-000000000021"
	file := filepath.Join(root, ".omp", "agent", "sessions", "fixture", "saved.jsonl")
	must(os.MkdirAll(filepath.Dir(file), 0700))
	at := time.Now().UTC().Truncate(time.Second).Add(-4 * time.Hour)
	data := fmt.Sprintf(`{"type":"title","title":"Design notes"}
{"type":"session","version":3,"id":%q,"cwd":%q}
{"type":"message","timestamp":%q,"message":{"role":"assistant","model":"fixture-model","content":"journal answer"}}
`, id, root, at.Format(time.RFC3339))
	must(os.WriteFile(file, []byte(data), 0600))
	must(meta.Save(id, meta.Meta{Name: "Saved worker"}))
	bin := filepath.Join(root, ".local", "bin", "omp")
	must(os.MkdirAll(filepath.Dir(bin), 0700))
	exe, err := os.Executable()
	must(err)
	must(exec.Command("/bin/cp", "-c", exe, bin).Run())
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	must(err)
	defer f.Close()
	const run = "-test.run=^TestRestoredTernPickerAndList$"
	writer := exec.CommandContext(t.Context(), bin, run)
	writer.Env = append(os.Environ(), "AX_TEST_TERN_ROLE=writer")
	writer.ExtraFiles = []*os.File{f}
	terminal, err := pty.Start(writer)
	must(err)
	defer func() { terminal.Close(); writer.Process.Kill(); writer.Wait() }()
	t.Setenv("FG", strconv.Itoa(writer.Process.Pid))
	t.Setenv("REPORT", file)
	a := App{mux: mux.New("tern")}
	check := func(activity string) {
		t.Helper()
		out := captureStdout(t, func() { a.List([]string{"--all", "--json"}) })
		var rep wire.Report
		must(json.Unmarshal([]byte(out), &rep))
		if len(rep.Sessions) != 1 {
			t.Fatalf("duplicate or missing Session: %s", out)
		}
		s := rep.Sessions[0]
		if s.ID != id || s.Name != "Saved worker" || s.Model != "fixture-model" || s.State != state.Live || s.Activity != activity || !s.Last.Equal(at) || !adopt.IsNativeID(s.ViewPaneID) || !s.ObservedOnly || len(s.LocationKeys) != 0 {
			t.Fatalf("wrong Session evidence: %s", out)
		}
		if !slices.ContainsFunc(rep.Locations, func(l wire.Location) bool { return l.WindowID == "2" && slices.Equal(l.Agents, []string{id}) }) {
			t.Fatalf("missing live Target: %+v", rep.Locations)
		}
	}
	check(state.Working)
	t.Run("attach", func(t *testing.T) {
		expectExit(t, 1)
		out := captureStderr(t, func() { a.Attach([]string{id}) })
		if !strings.Contains(out, "original terminal") || !strings.Contains(out, "ax list --all --json") {
			t.Fatalf("missing observed-only recovery: %s", out)
		}
		if _, err := os.Stat(filepath.Join(root, "focused")); !os.IsNotExist(err) {
			t.Fatal("attach treated an observation as a focus route")
		}
	})
	v := a.loadPickView()
	if len(v.Sessions) != 1 || v.Sessions[0].ID != id || v.Sessions[0].LivePane != "" || v.Sessions[0].File != file || v.OriginKey() != id || v.Meta[id].LocationPath != "Project / Review" || v.Meta[id].Activity != state.Working {
		t.Fatalf("picker: %+v %+v", v.Sessions, v.Meta)
	}
	if _, bound := v.Inventory.LiveSessions[id]; bound || v.Inventory.Panes[0].SessionVerified || v.Inventory.Panes[0].SessionID != "" {
		t.Fatal("display evidence became an owner")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, run)
	cmd.Env = append(os.Environ(), "AX_TEST_TERN_ROLE=picker")
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 150})
	must(err)
	defer func() {
		tty.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	readUntil := func(want ...string) {
		t.Helper()
		var output strings.Builder
		buf := make([]byte, 8192)
		for {
			n, err := tty.Read(buf)
			output.Write(buf[:n])
			text := view.StripANSI(output.String())
			if !slices.ContainsFunc(want, func(s string) bool { return !strings.Contains(text, s) }) {
				return
			}
			if err != nil {
				t.Fatalf("missing %v on terminal: %v: %s", want, err, text)
			}
		}
	}
	readUntil("Saved worker", "working", "4h", "journal answer")
	at = time.Now().UTC().Truncate(time.Second)
	_, err = fmt.Fprintf(f, `{"type":"message","timestamp":%q,"message":{"role":"assistant","model":"fixture-model","content":"fresh answer"}}`+"\n", at.Format(time.RFC3339))
	must(err)
	must(os.WriteFile(filepath.Join(root, "idle"), nil, 0600))
	readUntil("idle", "now", "fresh answer")
	_, err = tty.WriteString("\r")
	must(err)
	go io.Copy(io.Discard, tty)
	must(cmd.Wait())
	_, err = os.Stat(filepath.Join(root, "focused"))
	must(err)
	check(state.Idle)
	if rex != "" {
		t.Run("RexObserver", func(t *testing.T) {
			testRexObserver(t, rex, exe, run, root, id, f)
		})
	}
	t.Setenv("REPORT", file+".replaced")
	batch := service.OpenBatch{Config: v.Config, Mux: a.mux, Sessions: v.Sessions, Observed: v.OMPViews, Focus: true}
	if _, err := batch.Visit(t.Context(), v.Sessions[0]); err == nil {
		t.Fatal("stale journal authorized a visit")
	}
	v = a.loadPickView()
	if len(v.Sessions) != 2 || v.Meta[id].State == state.Live || len(v.OMPViews) != 0 {
		t.Fatalf("loss of evidence did not split the rows: %+v %+v", v.Sessions, v.Meta)
	}
}
