package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
)

type observerOutput func([]byte) (int, error)

func (w observerOutput) Write(b []byte) (int, error) { return w(b) }

func appendObserverTurns(t *testing.T, file string, messages ...string) {
	t.Helper()
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, msg := range messages {
		if _, err := fmt.Fprintf(f, `{"type":"message","message":{"role":"assistant","content":"\u001b[31m%s\u001b[0m"}}`+"\n", msg); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTernOMPJournalFD(t *testing.T) {
	binary, err := os.Stat("/bin/cat")
	if err != nil {
		t.Fatal(err)
	}
	stat := binary.Sys().(*syscall.Stat_t)
	header := "p123\x00\n"
	text := fmt.Sprintf("ftxt\x00a \x00D%#x\x00i%d\x00n/bin/cat\x00\n", stat.Dev, stat.Ino)
	write := "f57\x00aw\x00D0x1000011\x00i567\x00n/work/session.jsonl\x00\n"
	read := strings.Replace(write, "aw", "ar", 1)
	const file = "/work/session.jsonl"
	if fd, ok := parseJournalFD(header+text+read+write, 123, file, binary); !ok || fd.ino != 567 || fd.dev != 0x1000011 {
		t.Fatalf("missing writer: %+v", fd)
	}
	for name, data := range map[string]string{
		"wrong pid":       "p1234\x00\n" + text + write,
		"wrong image":     header + write,
		"readonly":        header + text + read,
		"different path":  header + text + strings.Replace(write, file, "/other"+file, 1),
		"ambiguous":       header + text + write + strings.Replace(write, file, "/new.jsonl", 1),
		"other process":   header + text + "p42\x00\n" + write,
		"cross fd":        header + text + "f8\x00aw\x00n/other\x00\n" + read,
		"injected fields": header + text + "f9\x00ar\x00n/foo\nf57\naw\nn" + file + "\x00\n",
		"truncated":       header + text + strings.TrimSuffix(write, "\n"),
	} {
		if _, ok := parseJournalFD(data, 123, file, binary); ok {
			t.Errorf("accepted %s", name)
		}
	}
}

const ternJournalCLI = `#!/bin/sh
set -eu
[ "$TERN_DAEMON_SOCKET" = "$HOME/d.sock" ] && [ "$TERN_PANE_SOCKET" = "$HOME/d.sock" ] || exit 1
if [ -n "${CALLS:-}" ]; then echo "$1 ${5:-}" >> "$CALLS"; fi
if [ "$1" = inspect ]; then
  printf '{"clients":[{"kind":"window","window":""}],"panes":[{"pane":3,"working":%s,"omp_session_file":"%s"}%s]}\n' "${JOURNAL_WORKING:-true}" "$REPORT" "${REPORTS:-}"
  exit
fi
[ "$2" = --window ] && [ "$3" = '' ] || exit 2
case "$1" in
  ls) printf '{"sessions":[{"id":1,"tabs":[{"id":2,"blocks":[{"id":3,"live":true,"cwd":"%s"}%s]}]}],"detached":[]}\n' "$HOME" "${BLOCKS:-}";;
  process)
    pid=0
    if [ "$5" = 3 ]; then pid=$FG
    elif [ -f "$HOME/pid-$5" ]; then read -r pid < "$HOME/pid-$5"; fi
    printf '{"pane":%s,"group":%s,"foreground":{"pid":%s}}\n' "$5" "$pid" "$pid";;
  capture) echo 'native screen';;
  *) exit 3;;
esac
`

func TestTernOMPSavedSessionAndTurns(t *testing.T) {
	if os.Getenv("AX_JOURNAL_TEST_CHILD") == "1" {
		// Keep the inherited fd open in a non-platform binary: SIP can hide
		// the process arguments of Apple's executables from the mux.
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	root, err := os.MkdirTemp("/private/tmp", "ax-journal-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "PATH"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("AX_ORIGIN_TERN_PANE", "")
	for _, key := range []string{"REPORTS", "BLOCKS", "CALLS", "JOURNAL_WORKING"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_WINDOW_KEY", "")
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "d.sock"))
	ln, err := net.Listen("unix", os.Getenv("TERN_PANE_SOCKET"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(os.Getenv("TERN_EXE"), []byte(ternJournalCLI), 0700))
	managed := filepath.Join(root, "omp")
	bin := filepath.Join(managed, "bin", "omp")
	versions := filepath.Join(managed, "versions")
	must(os.MkdirAll(filepath.Dir(bin), 0700))
	must(os.MkdirAll(versions, 0700))
	// A real foreground process with a writable descriptor, but no agent,
	// network, user Sessions, extension, or permission to send input.
	exe, err := os.Executable()
	must(err)
	old := filepath.Join(versions, "19.8.8")
	must(exec.Command("/bin/cp", "-c", exe, old).Run())
	must(os.Symlink(old, bin))
	standalone := filepath.Join(root, "standalone")
	must(os.Mkdir(standalone, 0700))
	must(os.Symlink("/bin/cat", filepath.Join(standalone, "omp")))
	t.Setenv("PATH", standalone)
	const id = "10000000-0000-4000-8000-000000000051"
	file := filepath.Join(root, "renamed.jsonl")
	var data strings.Builder
	fmt.Fprintf(&data, "{\"type\":\"title\",\"title\":\"Journal\"}\n{\"type\":\"session\",\"version\":3,\"id\":%q}\n", id)
	for i := range 90 {
		fmt.Fprintf(&data, "{\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":\"question %d\"}}\n", i)
	}
	data.WriteString(`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"read","arguments":{"path":"input"}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"call","content":"private result"}}
{"type":"message","message":{"role":"assistant","content":"saved answer"}}
`)
	must(os.WriteFile(file, []byte(data.String()), 0600))
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
	must(err)
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestTernOMPSavedSessionAndTurns$")
	cmd.Env = append(os.Environ(), "AX_JOURNAL_TEST_CHILD=1")
	cmd.ExtraFiles = []*os.File{f}
	terminal, err := pty.Start(cmd)
	f.Close()
	must(err)
	defer func() {
		terminal.Close()
		cmd.Process.Kill()
		cmd.Wait()
	}()
	must(os.Remove(bin))
	must(os.WriteFile(filepath.Join(versions, "19.8.9"), []byte("new version"), 0700))
	must(os.Symlink(filepath.Join(versions, "19.8.9"), bin))
	for _, name := range []string{"19.8.8-dev", "19.8", "omp", "../19.8.8"} {
		if ternOMPExecutable(managed, bin, name) != nil {
			t.Fatalf("accepted non-stock executable %q", name)
		}
	}
	if ternOMPExecutable(managed, filepath.Join(standalone, "omp"), "19.8.8") != nil {
		t.Fatal("accepted unrelated launch path with the same executable name")
	}
	t.Setenv("FG", strconv.Itoa(cmd.Process.Pid))
	t.Setenv("REPORT", file)
	cfg := config.Default()
	m := mux.New("tern")
	rows, _, inv, err := adopt.Discover(m, nil, cfg.HarnessNames())
	must(err)
	if len(rows) != 1 || !adopt.IsNativeID(rows[0].ID) {
		t.Fatalf("missing native row: %+v, panes: %+v", rows, inv.Panes)
	}
	key := rows[0].ID
	pane := inv.LiveSessions[key]
	saved := session.Session{Details: session.Details{ID: id, Harness: "omp", Name: "indexed name", Dir: root}, Format: "omp", File: file}
	indexed := []session.Session{saved}
	if got, working, ok := ternOMPSavedSession(t.Context(), m, pane, indexed); !ok || !working || got.ID != id || got.File != file || got.Name != saved.Name {
		t.Fatalf("missed managed previous version: %+v working=%v ok=%v", got, working, ok)
	}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return indexed }})
	text, status, err := svc.ReadTurns(t.Context(), key, 24, false, true)
	must(err)
	if len(text) != 24 || text[0].Text != "question 67" || text[23].Role != "assistant" || text[23].Text != "saved answer" || !status.Empty() {
		t.Fatalf("wrong text history: %+v", text)
	}
	turns, _, err := svc.ReadTurnsWithOptions(t.Context(), key, TurnOptions{Limit: 80, IncludeTools: true, TraceSummary: true})
	must(err)
	if len(turns) != 80 || turns[0].Text != "question 12" || turns[78].Role != "trace" || len(turns[78].Trace) != 1 || turns[78].Trace[0].Name != "read" || turns[78].Trace[0].Output != "" || turns[79].Text != "saved answer" {
		t.Fatalf("wrong summarized history: %+v", turns)
	}
	t.Run("busy window", func(t *testing.T) {
		var blocks, reports strings.Builder
		for i := 4; i <= 28; i++ {
			fmt.Fprintf(&blocks, `,{"id":%d,"live":true,"cwd":%q}`, i, root)
			if i > 8 {
				continue
			}
			path := filepath.Join(root, fmt.Sprintf("worker-%d.jsonl", i))
			fmt.Fprintf(&reports, `,{"pane":%d,"working":true,"omp_session_file":%q}`, i, path)
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0600)
			if err != nil {
				t.Fatal(err)
			}
			worker := exec.CommandContext(t.Context(), old, "-test.run=^TestTernOMPSavedSessionAndTurns$")
			worker.Args[0] = bin
			worker.Env = cmd.Env
			worker.ExtraFiles = []*os.File{f}
			pt, err := pty.Start(worker)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				pt.Close()
				worker.Process.Kill()
				worker.Wait()
			}()
			if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("pid-%d", i)), []byte(fmt.Sprintln(worker.Process.Pid)), 0600); err != nil {
				t.Fatal(err)
			}
		}
		log := filepath.Join(root, "calls")
		t.Setenv("BLOCKS", blocks.String())
		t.Setenv("REPORTS", reports.String())
		t.Setenv("CALLS", log)
		check := func(name string, processes, inspections int, fn func()) {
			t.Helper()
			if err := os.WriteFile(log, nil, 0600); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			fn()
			elapsed := time.Since(start)
			calls, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			p, insp := strings.Count(string(calls), "process "), strings.Count(string(calls), "inspect ")
			t.Logf("%s: %s, process=%d inspect=%d", name, elapsed, p, insp)
			if p != processes || insp != inspections {
				t.Fatalf("%s: unexpected native probes: %s", name, calls)
			}
		}
		check("full discovery", 26, 0, func() {
			got, err := discoverSessionPane(m, nil, cfg.HarnessNames(), key)
			if err != nil || got.ID != pane.ID {
				t.Fatalf("missing baseline pane: %v", err)
			}
		})
		check("native discovery", 6, 1, func() {
			got, err := discoverTurnPane(t.Context(), m, nil, cfg.HarnessNames(), key)
			if err != nil || got.ID != pane.ID {
				t.Fatalf("missing exact pane: %v", err)
			}
		})
		for _, target := range []string{key, id} {
			native := target == key
			probes := 3
			if native {
				probes = 8
			}
			check("summary "+target, probes, 3, func() {
				got, status, err := svc.ReadTurnsWithOptions(t.Context(), target, TurnOptions{Limit: 80, IncludeTools: true, TraceSummary: true, IncludeStatus: true})
				if err != nil || len(got) != 80 || got[79].Text != "saved answer" || len(got[78].Trace) != 1 || got[78].Trace[0].Output != "" || (!native && status.Phase != "working") || (native && !status.Empty()) {
					t.Fatalf("summary: count=%d status=%+v err=%v", len(got), status, err)
				}
			})
			probes, inspections := 0, 0
			if native {
				probes, inspections = 8, 3
			}
			check("text "+target, probes, inspections, func() {
				got, status, err := svc.ReadTurns(t.Context(), target, 24, false, false)
				if err != nil || len(got) != 24 || got[23].Text != "saved answer" || !status.Empty() {
					t.Fatalf("text: count=%d status=%+v err=%v", len(got), status, err)
				}
			})
		}
		t.Setenv("REPORT", file+".switched")
		if got, status, err := svc.TurnsWithStatus(t.Context(), id, 24, false); err != nil || len(got) != 24 || !status.Empty() {
			t.Fatalf("UUID retained a switched writer: count=%d status=%+v err=%v", len(got), status, err)
		}
	})
	if svc.CanonicalSessionKey(key) != key || pane.SessionVerified || pane.SessionID != "" {
		t.Fatal("read granted a Session binding")
	}
	if _, err := svc.OpenSessionMedia(t.Context(), key, "history.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pane acquired media authority: %v", err)
	}
	fallback := func() {
		t.Helper()
		got, err := svc.Turns(t.Context(), key, 24, false)
		if err != nil || len(got) != 1 || got[0].Role != "screen" || got[0].Text != "native screen" {
			t.Fatalf("expected original screen fallback: %+v %v", got, err)
		}
	}
	t.Setenv("REPORT", filepath.Join(root, id+".jsonl"))
	fallback()
	t.Setenv("REPORT", file)
	indexed[0].ID = "stale-index"
	fallback()
	indexed[0] = saved
	for _, key := range []string{"REPORT", "FG"} {
		orig := os.Getenv(key)
		_, _, ok := withTernOMPJournal(t.Context(), m, pane, indexed, func(session.Session) {
			t.Setenv(key, "1")
		})
		if ok || os.Getenv(key) == orig {
			t.Fatalf("failed to discard a switch of %s during read", key)
		}
		t.Setenv(key, orig)
	}
	t.Run("read-only follow", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		appendObserverTurns(t, file, strings.Repeat("long message ", 1000))
		source := ternObserverSource(pane, saved)
		var seen strings.Builder
		output := observerOutput(func(b []byte) (int, error) {
			text := string(b)
			switch {
			case strings.Contains(text, "saved answer"):
				appendObserverTurns(t, file, "same answer", "same answer", "last answer")
			case strings.Contains(text, "last answer"):
				t.Setenv("REPORT", file+".switched")
				appendObserverTurns(t, file, "wrong source")
			}
			return seen.Write(b)
		})
		err := followTernJournal(ctx, m, pane, saved, source, output)
		got := seen.String()
		if !errors.Is(err, errObserverChanged) || !strings.Contains(got, "Read-only") || strings.Contains(got, "[user] question 67") ||
			!strings.Contains(got, "[user] question 68") || !strings.Contains(got, "[truncated]") || len(got) > 10000 ||
			strings.Count(got, "saved answer") != 1 || strings.Count(got, "[assistant] same answer") != 2 ||
			!strings.Contains(got, "last answer") || strings.Contains(got, "private result") || strings.Contains(got, "wrong source") || strings.Contains(got, "\x1b") {
			t.Fatalf("observer: %v, %q", err, got)
		}
	})
	source := ternObserverSource(pane, saved)
	must(os.Rename(file, file+".old"))
	must(os.WriteFile(file, []byte(data.String()), 0600))
	if source == "" || ternObserverSource(pane, saved) == source {
		t.Fatal("replacement journal retained the observer identity")
	}
	fallback()
	must(os.Rename(file+".old", file))
	t.Run("standalone idle", func(t *testing.T) {
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		local := filepath.Join(root, ".local", "bin", "omp")
		must(os.MkdirAll(filepath.Dir(local), 0700))
		must(exec.Command("/bin/cp", "-c", exe, local).Run())
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_APPEND, 0)
		must(err)
		cmd := exec.CommandContext(t.Context(), local, "-test.run=^TestTernOMPSavedSessionAndTurns$")
		cmd.Env = append(os.Environ(), "AX_JOURNAL_TEST_CHILD=1")
		cmd.ExtraFiles = []*os.File{f}
		terminal, err := pty.Start(cmd)
		f.Close()
		must(err)
		defer func() {
			terminal.Close()
			cmd.Process.Kill()
			cmd.Wait()
		}()
		p := pane
		p.PID = cmd.Process.Pid
		t.Setenv("FG", strconv.Itoa(p.PID))
		t.Setenv("JOURNAL_WORKING", "false")
		check := func(want bool) {
			t.Helper()
			got, working, ok := muxOMPSavedSession(t.Context(), m, p, indexed)
			if ok != want || working || ok && got.ID != id {
				t.Fatalf("standalone: %q, working=%v ok=%v, want match=%v", got.ID, working, ok, want)
			}
		}
		check(true)
		t.Setenv("REPORT", file+".unrelated")
		check(false)
		t.Setenv("REPORT", file)
		must(os.Chmod(local, 0777))
		check(false)
		must(os.Chmod(local, 0755))
		must(os.Rename(local, local+".old"))
		must(os.Symlink(local+".old", local))
		check(false)
		must(os.Remove(local))
		must(os.WriteFile(local, []byte("replacement"), 0755))
		check(false)
	})
	must(os.Chmod(old, 0777))
	fallback()
	must(os.Chmod(old, 0700))
	must(os.Rename(old, old+".old"))
	must(os.Symlink(old+".old", old))
	fallback()
	must(os.Remove(old))
	must(os.WriteFile(old, []byte("replacement"), 0700))
	fallback()
}
