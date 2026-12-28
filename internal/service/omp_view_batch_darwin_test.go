package service

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
)

// Several readers can arrive together (picker, list, API). Exercise real
// foreground groups and writable journals with more panes than probe workers.
func TestConcurrentTernOMPObservations(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.MkdirTemp("/private/tmp", "ax-views-")
	must(err)
	defer os.RemoveAll(root)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "PATH"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("AX_ORIGIN_TERN_PANE", "")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_WINDOW_KEY", "")
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "d.sock"))
	ln, err := net.Listen("unix", os.Getenv("TERN_PANE_SOCKET"))
	must(err)
	defer ln.Close()
	cli := strings.Replace(ternJournalCLI, "set -eu", `set -eu
if [ "$1" = process ] && [ -f "$HOME/switch" ]; then : > "$HOME/switched"; fi
if [ -f "$HOME/switched" ]; then REPORT="$REPORT.changed"; fi`, 1)
	must(os.WriteFile(os.Getenv("TERN_EXE"), []byte(cli), 0700))
	bin := filepath.Join(root, ".local", "bin", "omp")
	must(os.MkdirAll(filepath.Dir(bin), 0700))
	exe, err := os.Executable()
	must(err)
	must(exec.Command("/bin/cp", "-c", exe, bin).Run())
	const count = 8
	var blocks, reports strings.Builder
	var indexed []session.Session
	for i := 3; i < 3+count; i++ {
		id := fmt.Sprintf("30000000-0000-4000-8000-%012d", i)
		file := filepath.Join(root, id+".jsonl")
		indexed = append(indexed, session.Session{Details: session.Details{ID: id, Harness: "omp", Dir: root}, File: file})
		f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		must(err)
		_, err = fmt.Fprintf(f, "{\"type\":\"title\"}\n{\"type\":\"session\",\"version\":3,\"id\":%q}\n", id)
		must(err)
		cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestTernOMPSavedSessionAndTurns$")
		cmd.Env = append(os.Environ(), "AX_JOURNAL_TEST_CHILD=1")
		cmd.ExtraFiles = []*os.File{f}
		pt, err := pty.Start(cmd)
		f.Close()
		must(err)
		defer func() { pt.Close(); cmd.Process.Kill(); cmd.Wait() }()
		pid := strconv.Itoa(cmd.Process.Pid)
		if i == 3 {
			t.Setenv("FG", pid)
			t.Setenv("REPORT", file)
		} else {
			must(os.WriteFile(filepath.Join(root, fmt.Sprintf("pid-%d", i)), []byte(pid+"\n"), 0600))
			fmt.Fprintf(&blocks, `,{"id":%d,"live":true,"cwd":%q}`, i, root)
			fmt.Fprintf(&reports, `,{"pane":%d,"working":true,"omp_session_file":%q}`, i, file)
		}
	}
	t.Setenv("BLOCKS", blocks.String())
	t.Setenv("REPORTS", reports.String())
	t.Setenv("JOURNAL_WORKING", "true")
	t.Setenv("CALLS", "")
	m := mux.New("tern")
	_, _, inv, err := adopt.Discover(m, indexed, config.Default().HarnessNames())
	must(err)
	log := filepath.Join(root, "calls")
	t.Setenv("CALLS", log)
	const readers = 2
	var wg sync.WaitGroup
	for range readers {
		wg.Go(func() {
			views := ObserveOMPViews(t.Context(), m, inv, indexed)
			for i, row := range indexed {
				v := views[row.ID]
				p := inv.LiveSessions[v.NativeID]
				if !v.Working || !strings.HasSuffix(p.ID, "-"+strconv.Itoa(i+3)) || p.SessionID != "" || p.SessionVerified {
					t.Errorf("lost, swapped or bound %s: %+v", row.ID, v)
				}
			}
		})
	}
	wg.Wait()
	calls, err := os.ReadFile(log)
	must(err)
	for _, verb := range []string{"inspect ", "ls "} {
		if n := strings.Count(string(calls), verb); n != 2*readers {
			t.Fatalf("%s: %d full-window reads for %d simultaneous observations", verb, n, readers)
		}
	}
	must(os.WriteFile(filepath.Join(root, "switch"), nil, 0600))
	views := ObserveOMPViews(t.Context(), m, inv, indexed)
	if len(views) != count-1 || views[indexed[0].ID].NativeID != "" {
		t.Fatalf("switch during observation retained old owner or displaced sibling: %+v", views)
	}
}
