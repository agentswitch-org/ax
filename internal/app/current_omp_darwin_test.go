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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/creack/pty"
)

// Only the transport is simulated. The calling tool runs under the real
// foreground writer, whose launch environment and extension were lost.
func TestCurrentRestoredTernWriter(t *testing.T) {
	const run = "-test.run=^TestCurrentRestoredTernWriter$"
	const first = "a0000000-0000-4000-8000-000000000001"
	const next = "a0000000-0000-4000-8000-000000000002"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	switch os.Getenv("AX_TEST_CURRENT_ROLE") {
	case "tool":
		a := App{mux: mux.New("tern")}
		v := a.listView("", retention.All, false)
		want := os.Getenv("WANT")
		if want == "" {
			if got, err := resolveCurrent(v, false); err == nil || len(v.OMPViews) != 0 {
				t.Fatalf("foreign writer: %+v, %v", got, err)
			}
			return
		}
		native := v.OMPViews[want].NativeID
		if !adopt.IsNativeID(native) || v.Inventory.LiveSessions[native].SessionVerified || v.Inventory.LiveSessions[native].SessionID != "" {
			t.Fatalf("missing or actionable projection: %+v", v.OMPViews)
		}
		out := captureStdout(t, func() { a.Current([]string{"--json"}) })
		var got currentReport
		must(json.Unmarshal([]byte(out), &got))
		if got.ID != want || !got.Live || got.Source != "origin" || got.Harness != "omp" {
			t.Fatalf("current: %s", out)
		}
		preview := captureStdout(t, func() { a.Preview([]string{native}) })
		if !strings.Contains(preview, "\nSession: "+want+"\n\nrestored screen\n") {
			t.Fatalf("preview: %s", preview)
		}
		t.Setenv("REPORT", os.Getenv("REPORT")+".replaced")
		if got, err := resolveCurrent(a.listView("", retention.All, false), false); err == nil {
			t.Fatalf("stale journal: %+v", got)
		}
		if out := captureStdout(t, func() { a.Preview([]string{native}) }); !strings.Contains(out, "Session: not linked\n") {
			t.Fatalf("stale preview: %s", out)
		}
		return
	case "writer":
		root := os.Getenv("HOME")
		for _, id := range []string{first, next} {
			file := filepath.Join(root, ".omp", "agent", "sessions", "fixture", id+".jsonl")
			must(os.MkdirAll(filepath.Dir(file), 0700))
			f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			must(err)
			_, err = fmt.Fprintf(f, `{"type":"title","title":"Same"}
{"type":"session","version":3,"id":%q,"cwd":%q}
{"type":"message","message":{"role":"user","content":"test"}}
`, id, root)
			must(err)
			want := id
			if os.Getenv("AX_TEST_CURRENT_BIN") == "foreign" {
				want = ""
			}
			cmd := exec.Command(os.Getenv("TOOL"), run)
			cmd.Env = append(os.Environ(), "AX_TEST_CURRENT_ROLE=tool", "REPORT="+file, "FG="+strconv.Itoa(os.Getpid()), "WANT="+want)
			out, err := cmd.CombinedOutput()
			must(f.Close())
			if err != nil {
				t.Fatalf("tool: %v: %s", err, out)
			}
		}
		return
	}
	root, err := os.MkdirTemp("/private/tmp", "ax-origin-")
	must(err)
	defer os.RemoveAll(root)
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "PATH"} {
		t.Setenv(key, root)
	}
	for _, key := range []string{"AX_ORIGIN_TERN_PANE", "AX_SESSION_ID", "TERN_WINDOW_KEY", "TMUX", "TMUX_PANE", "OMP_PROFILE", "PI_PROFILE"} {
		t.Setenv(key, "")
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte("offline=true\nauto_stores=false\nmux='tern'\n"), 0600))
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "d.sock"))
	ln, err := net.Listen("unix", os.Getenv("TERN_PANE_SOCKET"))
	must(err)
	defer ln.Close()
	must(os.WriteFile(os.Getenv("TERN_EXE"), []byte(`#!/bin/sh
set -eu
case "$1" in
  ls) printf '{"sessions":[{"id":1,"tabs":[{"id":2,"blocks":[{"id":3,"live":true,"cwd":"%s"}]}]}],"detached":[]}\n' "$HOME";;
  process) printf '{"pane":3,"group":%s,"foreground":{"pid":%s}}\n' "$FG" "$FG";;
  inspect) printf '{"panes":[{"pane":3,"omp_session_file":"%s"}]}\n' "$REPORT";;
  capture) echo 'restored screen';;
  *) exit 1;;
esac
`), 0700))
	exe, err := os.Executable()
	must(err)
	for _, dir := range []string{".local/bin", "foreign"} {
		bin := filepath.Join(root, dir, "omp")
		must(os.MkdirAll(filepath.Dir(bin), 0700))
		must(exec.Command("/bin/cp", "-c", exe, bin).Run())
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		writer := exec.CommandContext(ctx, bin, run)
		writer.Env = append(os.Environ(), "AX_TEST_CURRENT_ROLE=writer", "TOOL="+exe, "AX_TEST_CURRENT_BIN="+dir, "GORACE=atexit_sleep_ms=0")
		terminal, err := pty.Start(writer)
		must(err)
		out, _ := io.ReadAll(terminal)
		terminal.Close()
		err = writer.Wait()
		cancel()
		if err != nil {
			t.Fatalf("%s: %v: %s", dir, err, out)
		}
	}
}
