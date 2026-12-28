//go:build darwin || linux

package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

func TestManagedViewerLocalPicker(t *testing.T) {
	home := isolate(t)
	writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TERM_PROGRAM", "iTerm.app")
	t.Setenv("OSC7577_TOKEN", "")
	start := func(label string) broker.Info {
		i, err := broker.Start(t.Context(), broker.Spec{ID: uuid.NewString(), Harness: "fixture", Dir: home, Env: os.Environ(), Argv: []string{"/bin/sh", "-c", `stty raw -echo; printf 'attached-%s' "$1"; exec /bin/cat`, "fixture", label}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { broker.Stop(context.Background(), i.ID, i.RunID) })
		if err := meta.Save(i.ID, meta.Meta{Name: label}); err != nil {
			t.Fatal(err)
		}
		return i
	}
	first, second := start("original"), start("destination")
	read := func(tty *os.File, marker string) string {
		t.Helper()
		deadline := time.AfterFunc(4*time.Second, func() { tty.Close() })
		defer deadline.Stop()
		var out strings.Builder
		var buf [16384]byte
		for !strings.Contains(view.StripANSI(out.String()), marker) {
			n, err := tty.Read(buf[:])
			out.Write(buf[:n])
			if err != nil {
				t.Fatalf("waiting for %q: %v: %s", marker, err, view.StripANSI(out.String()))
			}
		}
		return out.String()
	}
	attach := func(source ...string) (*exec.Cmd, *os.File) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"__ax_view", first.ID, first.RunID}, source...)...)
		tty, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: 160, Rows: 40})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			tty.Close()
			if cmd.ProcessState == nil {
				cmd.Process.Kill()
				cmd.Wait()
			}
		})
		read(tty, "attached-original")
		return cmd, tty
	}
	watcher, peer := attach()
	source := strings.Repeat("a", 64)
	client, tty := attach(source)
	checkSource := func(want string) {
		t.Helper()
		a := App{mux: mux.New("none")}
		out := captureStdout(t, func() { a.List([]string{"--all", "--json", "--popup-viewers"}) })
		var rep wire.Report
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		for _, run := range []broker.Info{first, second} {
			row := session.Session{Details: session.Details{ID: run.ID}, ManagedRunID: run.RunID}
			sources, err := popupSources(row, rep)
			if err != nil || sources[source] != (want == run.ID) || len(sources) != 1 {
				t.Fatalf("viewer on %q, probing %q: %v %v: %s", want, run.ID, sources, err, out)
			}
		}
		if _, err := popupSources(session.Session{Details: session.Details{ID: first.ID}, ManagedRunID: first.RunID}, censusList(t, a.mux)); err == nil {
			t.Fatal("ordinary/legacy report authorized popup reuse")
		}
		rep.Sessions[0].PopupSources = &[]string{source}
		rep.Sessions[1].PopupSources = &[]string{source}
		if _, err := popupSources(session.Session{Details: session.Details{ID: first.ID}, ManagedRunID: first.RunID}, rep); err == nil {
			t.Fatal("ambiguous source authorized popup reuse")
		}
	}
	checkSource(first.ID)
	opened := meta.OpenedAt(first.ID)
	tty.WriteString("\x13")
	time.Sleep(320 * time.Millisecond) // cross multiple terminal poll intervals
	tty.WriteString("a")
	read(tty, "destination")
	peer.WriteString("while-picking")
	if got := read(peer, "while-picking"); strings.Contains(got, "destination") || strings.Contains(got, "\x13a") {
		t.Fatalf("launcher leaked: %q", got)
	}
	tty.WriteString("\x03")
	read(tty, "while-picking")
	st, err := broker.Readiness(t.Context(), first.ID, first.RunID)
	if err != nil || st.InputSeq != 1 {
		t.Fatalf("picker changed shared input: %+v %v", st, err)
	}
	tty.WriteString("\x13a")
	read(tty, "destination")
	tty.WriteString("idestination\r\r")
	read(tty, "attached-destination")
	checkSource(second.ID)
	if info, ok := broker.Lookup(second.ID); !ok || info.RunID != second.RunID || !slices.Equal(info.Clients, []int{client.Process.Pid}) {
		t.Fatalf("wrong viewer generation: %+v", info)
	}
	tty.WriteString("\x13\x13aescaped")
	if got := read(tty, "escaped"); !strings.Contains(got, "\x13aescaped") {
		t.Fatalf("escaped prefix changed: %q", got)
	}
	tty.WriteString("\x1b[\x1d")
	drain := time.AfterFunc(4*time.Second, func() { tty.Close(); client.Process.Kill() })
	defer drain.Stop()
	io.Copy(io.Discard, tty)
	if err := client.Wait(); err != nil {
		t.Fatal(err)
	}
	if now, ok := broker.Lookup(second.ID); !ok || len(now.PopupSources) != 0 {
		t.Fatalf("detached viewer still present: %+v", now)
	}
	if !meta.OpenedAt(first.ID).Equal(opened) || meta.OpenedAt(second.ID).IsZero() {
		t.Fatal("switch or detach recorded a stale Session")
	}
	peer.WriteString("still-original")
	read(peer, "still-original")
	peer.WriteString("\x1d")
	io.Copy(io.Discard, peer)
	if err := watcher.Wait(); err != nil {
		t.Fatal(err)
	}
}
