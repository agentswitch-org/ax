package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

type recordingWindowMux struct {
	mux.Multiplexer
	loc      map[string]string
	opens    []openCall
	focuses  []string
	openErr  error
	focusErr error
	panes    []mux.Pane
}

func (m *recordingWindowMux) Active() bool     { return true }
func (m *recordingWindowMux) HasWindows() bool { return true }

func (m *recordingWindowMux) Panes() []mux.Pane {
	panes := append([]mux.Pane(nil), m.panes...)
	for id, target := range m.loc {
		panes = append(panes, mux.Pane{ID: target, Locator: target, SessionID: id, Tag: id})
	}
	return panes
}

func (m *recordingWindowMux) Focus(win string) error {
	m.focuses = append(m.focuses, win)
	return m.focusErr
}

func (m *recordingWindowMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	m.opens = append(m.opens, openCall{dir: dir, title: title, cmd: cmd, sessionID: sessionID, target: target, focus: focus})
	return m.openErr
}

func setupPickerAttachState(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if runtime.GOOS != "windows" {
		base, err := os.MkdirTemp("/tmp", "axs")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(base) })
		t.Setenv("XDG_RUNTIME_DIR", base)
	}
	writeAppCfg(t, "mux = \"tmux\"\n")
}

func expectExit(t *testing.T, want int) {
	t.Helper()
	old, got := exitFn, -1
	exitFn = func(code int) { got = code }
	t.Cleanup(func() {
		exitFn = old
		if got != want {
			t.Errorf("exit = %d, want %d", got, want)
		}
	})
}

func TestClaudeSubagentIsNotResumedAsStandaloneSession(t *testing.T) {
	for _, backend := range []string{"none", "tmux"} {
		t.Run(backend, func(t *testing.T) {
			setupPickerAttachState(t)
			expectExit(t, 1)
			local, remote := captureExec(t)
			s := session.Session{Details: session.Details{ID: "worker", Harness: "claude", Parent: "root", Subagent: true, Dir: t.TempDir()}}
			cfg := config.Default()
			mx := &recordingWindowMux{}
			a := App{mux: mx}
			if backend == "none" {
				a.mux = mux.New("none")
			}
			output := captureStderr(t, func() {
				a.act(finder.Choice{Config: cfg, Sessions: []session.Session{s}, Picked: []session.Session{s}})
			})
			if len(*local) != 0 || len(*remote) != 0 || len(mx.opens) != 0 || !strings.Contains(output, "parent session; open root") {
				t.Fatalf("subagent incorrectly launched: %s", output)
			}
		})
	}
}

func TestPickerOpensVerifiedHerdrViewerInTmux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX Core CLI fixture")
	}
	setupPickerAttachState(t)
	const id = "11111111-2222-4333-8444-555555555555"
	dir := t.TempDir()
	t.Setenv("TMUX", "fixture")
	t.Setenv("HC_SOCKET", "")
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	hc := filepath.Join(dir, "hc")
	if err := os.WriteFile(hc, []byte("#!/bin/sh\n[ \"$1\" = connect ] || exit 2\nread -r request\nprintf '%s' \"$AX_FIXTURE_REPLY\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	pid := os.Getpid()
	if err := live.StartDirect(id, pid, "pi"); err != nil {
		t.Fatal(err)
	}
	term := func(addr, label string, fg int) string {
		return fmt.Sprintf(`{"address":%q,"state":"live","labels":{"ax.session":%q,"ax.foreground":"%d"},"foreground":{"pid":%d}}`, addr, label, pid, fg)
	}
	owner := term("t76", id, pid)
	for _, tc := range []struct {
		name, terms string
		want        bool
	}{
		{"verified", owner, true}, {"other session", term("t76", "other", pid), false},
		{"stale foreground", term("t76", id, pid+1), false}, {"ambiguous", owner + "," + term("t77", id, pid), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AX_FIXTURE_REPLY", `{"id":1,"result":{"terminals":[`+tc.terms+`]}}`)
			if !tc.want {
				expectExit(t, 1)
			}
			mx := &recordingWindowMux{}
			s := session.Session{Details: session.Details{ID: id, Harness: "pi", Dir: dir}}
			choice := finder.Choice{Config: config.Config{Mux: "tmux"}, Sessions: []session.Session{s}, Picked: []session.Session{s}}
			stderr := captureStderr(t, func() { App{mux: mx}.act(choice) })
			if !tc.want {
				if len(mx.opens) != 0 || stderr == "" {
					t.Fatalf("unsafe open: %+v (%s)", mx.opens, stderr)
				}
				return
			}
			if len(mx.opens) != 1 || !strings.Contains(mx.opens[0].cmd, "'"+hc+"' 'attach' 't76'") || mx.opens[0].sessionID != id || !mx.opens[0].focus {
				t.Fatalf("expected native viewer in a tagged tmux pane: %+v (%s)", mx.opens, stderr)
			}
			mx.loc = map[string]string{id: "%8"}
			App{mux: mx}.act(choice)
			if len(mx.opens) != 1 || len(mx.focuses) != 1 || mx.focuses[0] != "%8" {
				t.Fatalf("did not reuse existing viewer: %+v", mx)
			}
		})
	}
}

func TestPickerRelinkFailureDoesNotLaunch(t *testing.T) {
	for _, broken := range []string{"truncated", "null", "blocked parent"} {
		t.Run(broken, func(t *testing.T) {
			expectExit(t, 1)
			isolate(t)
			path := axdir.StatePath("dirmap.json")
			data := []byte(`{"existing":"destination",`)
			if broken == "null" {
				data = []byte("null")
			}
			if broken == "blocked parent" {
				path = filepath.Dir(path)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			local, remote := captureExec(t)
			a := App{mux: inactiveMux{}, find: scriptedFinder{dir: dir}, dirs: staticDirs{dir}}
			stderr := captureStderr(t, func() {
				a.act(nomuxChoice(session.Session{Details: session.Details{
					ID: "relink-session", Harness: "claude", Dir: filepath.Join(t.TempDir(), "missing"),
				}}))
			})
			if !strings.Contains(stderr, "relink") || len(*local) != 0 || len(*remote) != 0 {
				t.Fatalf("failed relink must report an error without launching: stderr=%q local=%v remote=%v", stderr, *local, *remote)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != string(data) {
				t.Fatalf("failed relink changed existing data: %q, %v", got, err)
			}
		})
	}
}

func writeFreshDeadLiveRecord(t *testing.T, id, cmd string) {
	t.Helper()
	const deadPID = 99999999
	rec := fmt.Sprintf("0\t%d\tdirect:dead-start-token\t%s", deadPID, cmd)
	if err := os.WriteFile(filepath.Join(axdir.State("live"), id), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Remove(id) })

	e, ok := live.Snapshot()[id]
	if !ok {
		t.Fatalf("live snapshot missing test fixture %q", id)
	}
	if e.PID != deadPID || e.StartToken != "direct:dead-start-token" {
		t.Fatalf("test fixture identity changed: %#v", e)
	}
	if live.Running(e) {
		t.Fatalf("fresh dead-pid fixture unexpectedly verifies as running: %#v", e)
	}
}

func TestPickerSingleLocalPrefixReopensRealSessionID(t *testing.T) {
	setupPickerAttachState(t)
	const real = "11111111-2222-4333-8444-555555555555"
	mx := &recordingWindowMux{}
	a := App{mux: mx}

	stderr := captureStderr(t, func() {
		choice := nomuxChoice(session.Session{Details: session.Details{ID: real[:8], Harness: "claude"}})
		choice.Sessions = []session.Session{{Details: session.Details{ID: real, Harness: "claude"}}}
		a.act(choice)
	})

	if stderr != "" {
		t.Fatalf("picker attach wrote stderr: %s", stderr)
	}
	if len(mx.opens) != 1 {
		t.Fatalf("opens = %d, want 1: %#v", len(mx.opens), mx.opens)
	}
	open := mx.opens[0]
	if open.sessionID != real {
		t.Fatalf("opened sessionID = %q, want real id %q", open.sessionID, real)
	}
	if !open.focus {
		t.Fatal("single Enter reopen must focus the replacement window")
	}
	if !strings.Contains(open.cmd, real) || !shellCommandHasArg(open.cmd, "attach") {
		t.Fatalf("open command = %q, want an attach command for real id %q", open.cmd, real)
	}
}

func TestPickerSingleLocalExactSessionIDBeatsStaleAlias(t *testing.T) {
	setupPickerAttachState(t)
	const id = "alias-session"
	const other = "other-real-session"
	if err := writeAliasFixture(id, other); err != nil {
		t.Fatal(err)
	}
	mx := &recordingWindowMux{loc: map[string]string{
		id:    "@right",
		other: "@wrong",
	}}
	a := App{mux: mx}
	selected := session.Session{Details: session.Details{ID: id, Harness: "claude"}}
	choice := nomuxChoice(selected)
	choice.Sessions = []session.Session{selected, {Details: session.Details{ID: other, Harness: "claude"}}}

	stderr := captureStderr(t, func() {
		a.act(choice)
	})

	if stderr != "" {
		t.Fatalf("picker attach wrote stderr: %s", stderr)
	}
	if len(mx.focuses) != 1 || mx.focuses[0] != "@right" {
		t.Fatalf("focuses = %#v, want exact selected row window @right", mx.focuses)
	}
	if len(mx.opens) != 0 {
		t.Fatalf("opens = %#v, want no replacement when exact row window exists", mx.opens)
	}
}

func TestPickerSingleLocalExactSessionIDNoWindowIgnoresStaleAliasWindow(t *testing.T) {
	setupPickerAttachState(t)
	const id = "alias-session"
	const other = "other-real-session"
	if err := writeAliasFixture(id, other); err != nil {
		t.Fatal(err)
	}
	mx := &recordingWindowMux{loc: map[string]string{
		other: "@wrong",
	}}
	a := App{mux: mx}
	selected := session.Session{Details: session.Details{ID: id, Harness: "claude"}}
	choice := nomuxChoice(selected)
	choice.Sessions = []session.Session{selected, {Details: session.Details{ID: other, Harness: "claude"}}}

	stderr := captureStderr(t, func() {
		a.act(choice)
	})

	if stderr != "" {
		t.Fatalf("picker attach wrote stderr: %s", stderr)
	}
	if len(mx.focuses) != 0 {
		t.Fatalf("focuses = %#v, want stale alias target left alone", mx.focuses)
	}
	if len(mx.opens) != 1 {
		t.Fatalf("opens = %d, want exact row replacement: %#v", len(mx.opens), mx.opens)
	}
	open := mx.opens[0]
	if open.sessionID != id || !open.focus {
		t.Fatalf("open = %#v, want focused replacement for exact id %q", open, id)
	}
	if strings.Contains(open.cmd, other) || !strings.Contains(open.cmd, id) {
		t.Fatalf("open command = %q, want exact id %q without stale alias target %q", open.cmd, id, other)
	}
}

func TestPickerOpenWindowsExactSessionIDNoWindowIgnoresStaleAliasWindow(t *testing.T) {
	setupPickerAttachState(t)
	const id = "alias-session"
	const other = "other-real-session"
	if err := writeAliasFixture(id, other); err != nil {
		t.Fatal(err)
	}
	mx := &recordingWindowMux{loc: map[string]string{
		other: "@wrong",
	}}
	a := App{mux: mx}
	selected := session.Session{Details: session.Details{ID: id, Harness: "claude"}}
	sessions := []session.Session{selected, {Details: session.Details{ID: other, Harness: "claude"}}}
	cfg := nomuxChoice().Config

	a.openWindows(cfg, []session.Session{selected}, sessions, nil)

	if len(mx.focuses) != 0 {
		t.Fatalf("focuses = %#v, want background reopen without focusing stale alias target", mx.focuses)
	}
	if len(mx.opens) != 1 {
		t.Fatalf("opens = %d, want exact row reopened: %#v", len(mx.opens), mx.opens)
	}
	open := mx.opens[0]
	if open.sessionID != id || open.focus {
		t.Fatalf("open = %#v, want background reopen for exact id %q", open, id)
	}
	if strings.Contains(open.cmd, other) || !strings.Contains(open.cmd, id) {
		t.Fatalf("open command = %q, want exact id %q without stale alias target %q", open.cmd, id, other)
	}
}

func shellCommandHasArg(cmd, arg string) bool {
	return strings.Contains(cmd, " "+arg+" ") ||
		strings.Contains(cmd, "'"+arg+"'") ||
		strings.Contains(cmd, "\""+arg+"\"")
}

func TestPickerSingleLocalFreshButNotRunningHeartbeatOpensReplacement(t *testing.T) {
	setupPickerAttachState(t)
	const id = "fresh-dead"
	writeFreshDeadLiveRecord(t, id, "claude --resume fresh-dead")
	mx := &recordingWindowMux{}
	a := App{mux: mx}

	stderr := captureStderr(t, func() {
		a.act(nomuxChoice(session.Session{Details: session.Details{ID: id, Harness: "claude"}}))
	})

	if stderr != "" {
		t.Fatalf("picker attach wrote stderr: %s", stderr)
	}
	if len(mx.opens) != 1 {
		t.Fatalf("opens = %d, want replacement window: %#v", len(mx.opens), mx.opens)
	}
	open := mx.opens[0]
	if open.sessionID != id || !open.focus {
		t.Fatalf("open = %#v, want focused replacement for %q", open, id)
	}
}

func TestPickerSingleLocalOpenFailureReported(t *testing.T) {
	expectExit(t, 1)
	setupPickerAttachState(t)
	const id = "open-fails"
	mx := &recordingWindowMux{openErr: errors.New("tmux is unavailable")}
	a := App{mux: mx}

	stderr := captureStderr(t, func() {
		a.act(nomuxChoice(session.Session{Details: session.Details{ID: id, Harness: "claude"}}))
	})

	if len(mx.opens) != 1 {
		t.Fatalf("opens = %d, want one attempted replacement", len(mx.opens))
	}
	if !strings.Contains(stderr, "open window") || !strings.Contains(stderr, "tmux is unavailable") {
		t.Fatalf("stderr = %q, want the tmux open failure", stderr)
	}
}

func TestAttachDirectFreshButNotRunningHeartbeatExecsReplacement(t *testing.T) {
	home := isolate(t)
	if runtime.GOOS != "windows" {
		base, err := os.MkdirTemp("/tmp", "axs")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(base) })
		t.Setenv("XDG_RUNTIME_DIR", base)
	}
	const id = "00000000-0000-0000-0000-00000000a742"
	writeClaudeTranscript(t, home, id, "still running")
	writeFreshDeadLiveRecord(t, id, "claude --resume "+id)

	var execs []string
	exitCode := -1
	origHeld, origExit := execSessionFn, exitFn
	execSessionFn = func(h config.Harness, s session.Session, override *string) error {
		execs = append(execs, s.ID+"\x00"+resumeCmd(h, s, override))
		return nil
	}
	exitFn = func(code int) { exitCode = code }
	t.Cleanup(func() {
		execSessionFn = origHeld
		exitFn = origExit
	})

	stderr := captureStderr(t, func() {
		App{mux: inactiveMux{}}.Attach([]string{id})
	})

	if stderr != "" {
		t.Fatalf("direct attach wrote stderr: %s", stderr)
	}
	if exitCode != -1 {
		t.Fatalf("exit code = %d, want no explicit exit", exitCode)
	}
	if len(execs) != 1 {
		t.Fatalf("direct attach execs = %#v, want one replacement holder", execs)
	}
	execID, execCmd, ok := strings.Cut(execs[0], "\x00")
	if !ok || execID != id || !strings.Contains(execCmd, id) {
		t.Fatalf("direct attach exec = %q, want resume for %q", execs[0], id)
	}
}

func TestAttachDirectAcceptsUniqueShortSessionID(t *testing.T) {
	home := isolate(t)
	const id = "12345678-0000-4000-8000-000000000001"
	writeClaudeTranscript(t, home, id, "short id target")

	var execs []string
	exitCode := -1
	origHeld, origExit := execSessionFn, exitFn
	execSessionFn = func(h config.Harness, s session.Session, override *string) error {
		execs = append(execs, s.ID+"\x00"+resumeCmd(h, s, override))
		return nil
	}
	exitFn = func(code int) { exitCode = code }
	t.Cleanup(func() {
		execSessionFn = origHeld
		exitFn = origExit
	})

	stderr := captureStderr(t, func() {
		App{mux: inactiveMux{}}.Attach([]string{"12345678"})
	})

	if stderr != "" {
		t.Fatalf("direct attach wrote stderr: %s", stderr)
	}
	if exitCode != -1 {
		t.Fatalf("exit code = %d, want no explicit exit", exitCode)
	}
	if len(execs) != 1 {
		t.Fatalf("direct attach execs = %#v, want one replacement holder", execs)
	}
	execID, execCmd, ok := strings.Cut(execs[0], "\x00")
	if !ok || execID != id || !strings.Contains(execCmd, id) {
		t.Fatalf("direct attach exec = %q, want resume for %q", execs[0], id)
	}
}

func TestPickerFocusRecordsLastOpened(t *testing.T) {
	setupPickerAttachState(t)
	mx := &recordingWindowMux{loc: map[string]string{"chat": "%7"}}
	s := session.Session{Details: session.Details{ID: "chat", Harness: "claude"}}
	before := time.Now()
	App{mux: mx}.act(finder.Choice{Picked: []session.Session{s}, Sessions: []session.Session{s}, Config: nomuxChoice().Config})
	if got := meta.OpenedAt("chat"); got.Before(before) {
		t.Fatalf("focus did not record opening: %v", got)
	}
	if len(mx.focuses) != 1 || mx.focuses[0] != "%7" || len(mx.opens) != 0 {
		t.Fatalf("focus duplicated session: %+v", mx)
	}
}

func TestPickerFocusFailureDoesNotDuplicateSession(t *testing.T) {
	expectExit(t, 1)
	setupPickerAttachState(t)
	mx := &recordingWindowMux{loc: map[string]string{"chat": "%7"}, focusErr: errors.New("client disconnected")}
	s := session.Session{Details: session.Details{ID: "chat", Harness: "claude"}}
	App{mux: mx}.act(finder.Choice{Picked: []session.Session{s}, Sessions: []session.Session{s}, Config: nomuxChoice().Config})
	if len(mx.opens) != 0 || !meta.OpenedAt("chat").IsZero() {
		t.Fatal("failed focus opened a duplicate or recorded success")
	}
}

func TestRexPopupRejectsFailedFocusWithoutExit(t *testing.T) {
	isolate(t)
	expectExit(t, -1)
	for _, key := range []string{"TMUX", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:10000000-0000-4000-8000-000000000001")
	t.Setenv("AX_REX_ORIGIN", "block:10000000-0000-4000-8000-000000000002")
	if mux.DetectedName() != "rex" {
		t.Skip("Rex caller detection unavailable")
	}
	mx := &recordingWindowMux{loc: map[string]string{"chat": "%7"}, focusErr: errors.New("Rex: check Remote Control or switch tabs manually")}
	choice := nomuxChoice(session.Session{Details: session.Details{ID: "chat", Harness: "claude"}})
	err := (App{mux: mx}).act(choice)
	if rejected, ok := err.(finder.SelectionError); !ok || rejected.Error() != mx.focusErr.Error() {
		t.Fatalf("lost popup error: %v", err)
	}
	if len(mx.focuses) != 1 || len(mx.opens) != 0 || !meta.OpenedAt("chat").IsZero() {
		t.Fatal("retried or recorded failed Rex focus")
	}
}

type unavailableInventoryMux struct{ recordingWindowMux }

func (*unavailableInventoryMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{}, errors.New("fixture inventory unavailable")
}

func TestUnavailableInventoryBlocksResume(t *testing.T) {
	home := isolate(t)
	setupPickerAttachState(t)
	mx := &unavailableInventoryMux{}
	a := App{mux: mx}
	const id = "00000000-0000-0000-0000-000000000101"
	writeClaudeTranscript(t, home, id, "existing session")
	s := session.Session{Details: session.Details{ID: id, Harness: "claude"}}
	choice := nomuxChoice(s)
	choice.Sessions = choice.Picked
	old := execSessionFn
	t.Cleanup(func() { execSessionFn = old })
	execSessionFn = func(config.Harness, session.Session, *string) error {
		t.Fatal("resumed while inventory was unavailable")
		return nil
	}
	t.Run("picker", func(t *testing.T) { expectExit(t, 1); a.act(choice) })
	t.Run("attach", func(t *testing.T) { expectExit(t, 1); a.Attach([]string{id}) })
	if n, err := a.openWindows(choice.Config, choice.Sessions, choice.Picked, nil); n != 0 || err == nil || len(mx.opens) != 0 {
		t.Fatalf("opened %d, calls %v, error %v", n, mx.opens, err)
	}
}

func TestAttachPrefixAndExactSessionUseNativeResume(t *testing.T) {
	home := isolate(t)
	setupPickerAttachState(t)
	const id = "00000000-0000-0000-0000-000000000101"
	const other = "00000000-0000-0000-0000-000000000202"
	writeClaudeTranscript(t, home, id, "exact target")
	writeClaudeTranscript(t, home, other, "other target")
	for alias, target := range map[string]string{"alias-session": id, id: other} {
		if err := writeAliasFixture(alias, target); err != nil {
			t.Fatal(err)
		}
	}
	old := execSessionFn
	t.Cleanup(func() { execSessionFn = old })
	for _, input := range []string{id[:35], id} {
		var got string
		execSessionFn = func(_ config.Harness, s session.Session, _ *string) error { got = s.ID; return nil }
		App{mux: inactiveMux{}}.Attach([]string{input})
		if got != id {
			t.Fatalf("attach %q resumed %q, want %q", input, got, id)
		}
	}
}

func TestAttachRejectsMultipleSessionsBeforeVisit(t *testing.T) {
	home := isolate(t)
	const id = "00000000-0000-4000-8000-000000000108"
	writeClaudeTranscript(t, home, id, "first")
	writeAppCfg(t, "auto_stores=false\n[[host]]\nname='fixture'\ntransport='ssh fixture'\nshell='posix'\n")
	m := &recordingWindowMux{loc: map[string]string{id: "first"}}
	old := execRemoteAttachFn
	t.Cleanup(func() { execRemoteAttachFn = old })
	execRemoteAttachFn = func(string) { t.Fatal("forwarded ambiguous attach") }
	for _, args := range [][]string{{id, "other"}, {"fixture/" + id, "--", "other"}} {
		t.Run(args[0], func(t *testing.T) {
			expectExit(t, 2)
			out := captureStderr(t, func() { App{mux: m}.Attach(args) })
			if len(m.focuses) != 0 || !strings.Contains(out, "one Session ID") {
				t.Fatalf("ambiguous attach: focus=%v stderr=%q", m.focuses, out)
			}
		})
	}
}

func TestAttachRejectsRetiredSupervisorFlags(t *testing.T) {
	for _, args := range [][]string{{"id", "--cmd", "shell"}, {"id", "--cmd-file", "file"}, {"id", "--adopt", "claude"}, {"id", "--args"}} {
		if _, _, _, err := parseAttachArgs(args); err == nil {
			t.Fatalf("accepted invalid attach arguments: %q", args)
		}
	}
}

func TestAttachRoutesSessionAfterArgumentValue(t *testing.T) {
	home := isolate(t)
	const id = "00000000-0000-4000-8000-000000000108"
	writeClaudeTranscript(t, home, id, "argument routing")
	writeAppCfg(t, "auto_stores = false\n[[host]]\nname = 'fixture'\ntransport = 'ssh fixture'\nshell = 'posix'\n")
	oldSession, oldRemote, oldExit := execSessionFn, execRemoteAttachFn, exitFn
	t.Cleanup(func() { execSessionFn, execRemoteAttachFn, exitFn = oldSession, oldRemote, oldExit })
	for _, value := range []string{"tasks/context.md", "plain", "--host", "", "--model provider/model"} {
		for _, remote := range []bool{false, true} {
			t.Run(fmt.Sprintf("%q/remote=%t", value, remote), func(t *testing.T) {
				localCalls, remoteCalls, exited := 0, 0, false
				exitFn = func(int) { exited = true }
				execSessionFn = func(_ config.Harness, s session.Session, override *string) error {
					localCalls++
					if s.ID != id || override == nil || *override != value {
						t.Fatalf("resume changed session or override: %q %v", s.ID, override)
					}
					return nil
				}
				execRemoteAttachFn = func(cmd string) {
					remoteCalls++
					want, err := remoteInteractiveCommand(config.Host{Name: "fixture", Transport: "ssh fixture", Shell: "posix"}, "attach", "--args", value, id)
					if err != nil {
						t.Fatal(err)
					}
					if cmd != want {
						t.Fatalf("remote attach = %q, want %q", cmd, want)
					}
				}
				target := id
				if remote {
					target = "fixture/" + id
				}
				App{mux: inactiveMux{}}.Attach([]string{"--args", value, target})
				if exited || localCalls != boolInt(!remote) || remoteCalls != boolInt(remote) {
					t.Fatalf("local=%d remote=%d exited=%t", localCalls, remoteCalls, exited)
				}
			})
		}
	}
}

func TestAttachNativeLauncherDoesNotFocusItself(t *testing.T) {
	home := isolate(t)
	const id = "00000000-0000-4000-8000-000000000107"
	writeClaudeTranscript(t, home, id, "native resume")
	t.Setenv("TMUX_PANE", "")
	old := execSessionFn
	t.Cleanup(func() { execSessionFn = old })
	for _, own := range []string{id, "other-session"} {
		t.Setenv("AX_SESSION_ID", own)
		mx := &recordingWindowMux{loc: map[string]string{id: "native-tab"}}
		executed := false
		execSessionFn = func(_ config.Harness, s session.Session, _ *string) error {
			if s.ID != id {
				t.Fatalf("resumed %q, want %q", s.ID, id)
			}
			executed = true
			return nil
		}
		App{mux: mx}.Attach([]string{id})
		if executed != (own == id) || len(mx.focuses) != boolInt(own != id) {
			t.Fatalf("own identity %q: executed=%v focus=%v", own, executed, mx.focuses)
		}
	}
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func writeAliasFixture(from, to string) error {
	return os.WriteFile(filepath.Join(axdir.State("alias"), from), []byte(to), 0600)
}

func TestBackgroundWindowsReturnPartialOutcomes(t *testing.T) {
	setupPickerAttachState(t)
	mx := &recordingWindowMux{loc: map[string]string{"existing": "%fixture"}}
	cfg := nomuxChoice().Config
	picked := []session.Session{
		{Details: session.Details{ID: "openable", Harness: "claude", Dir: t.TempDir()}},
		{Details: session.Details{ID: "missing", Harness: "claude", Dir: filepath.Join(t.TempDir(), "missing")}},
		{Details: session.Details{ID: "existing", Harness: "claude"}},
	}
	n, err := (App{mux: mx}).openWindows(cfg, picked, picked, nil)
	if n != 1 || err == nil || !strings.Contains(err.Error(), "missing: directory does not exist") {
		t.Fatalf("opened=%d error=%v", n, err)
	}
	if len(mx.opens) != 1 || mx.opens[0].sessionID != "openable" || mx.opens[0].focus || len(mx.focuses) != 0 {
		t.Fatalf("wrong background action: %+v, %v", mx.opens, mx.focuses)
	}
}

func TestBackgroundWindowsReturnMultiplexerErrors(t *testing.T) {
	setupPickerAttachState(t)
	failure := errors.New("fixture multiplexer failure")
	mx := &recordingWindowMux{openErr: failure}
	cfg := nomuxChoice().Config
	picked := []session.Session{{Details: session.Details{ID: "first", Harness: "claude"}}, {Details: session.Details{ID: "second", Harness: "claude"}}}
	n, err := (App{mux: mx}).openWindows(cfg, picked, picked, nil)
	if n != 0 || !errors.Is(err, failure) || len(mx.opens) != 2 {
		t.Fatalf("opened=%d error=%v attempted=%d", n, err, len(mx.opens))
	}
	for _, id := range []string{"first", "second"} {
		if !strings.Contains(err.Error(), id+":") {
			t.Fatalf("missing failed session %s: %v", id, err)
		}
	}
}

type countedPaneMux struct {
	recordingWindowMux
	reads int
}

func (m *countedPaneMux) Panes() []mux.Pane {
	m.reads++
	return m.panes
}

func TestBatchOpeningUsesOnePaneSnapshot(t *testing.T) {
	setupPickerAttachState(t)
	for _, background := range []bool{false, true} {
		mx := &countedPaneMux{}
		var picked []session.Session
		for i := range 20 {
			id := fmt.Sprintf("existing-%d", i)
			picked = append(picked, session.Session{Details: session.Details{ID: id, Harness: "claude"}})
			mx.panes = append(mx.panes, mux.Pane{ID: fmt.Sprintf("%%%d", i), Locator: fmt.Sprintf("fixture:0.%d", i), SessionID: id, Tag: id})
		}
		choice := nomuxChoice(picked...)
		choice.Sessions = picked
		a := App{mux: mx}
		if background {
			if n, err := a.openWindows(choice.Config, picked, picked, nil); n != 0 || err != nil {
				t.Fatalf("opened=%d error=%v", n, err)
			}
		} else {
			a.act(choice)
		}
		if mx.reads != 1 || len(mx.opens) != 0 || len(mx.focuses) != 0 {
			t.Fatalf("background=%v: scans=%d opens=%d focuses=%d", background, mx.reads, len(mx.opens), len(mx.focuses))
		}
	}
}

func TestBatchOpeningDoesNotDuplicateResolvedAliases(t *testing.T) {
	setupPickerAttachState(t)
	s := session.Session{Details: session.Details{ID: "0123456789-session", Harness: "claude"}}
	alias := s
	alias.ID = "0123456789"
	for _, background := range []bool{false, true} {
		mx := &countedPaneMux{}
		choice := nomuxChoice(alias, s)
		choice.Sessions = []session.Session{s}
		a := App{mux: mx}
		if background {
			if n, err := a.openWindows(choice.Config, choice.Picked, choice.Sessions, nil); n != 1 || err != nil {
				t.Fatalf("opened=%d error=%v", n, err)
			}
		} else {
			a.act(choice)
		}
		if len(mx.opens) != 1 || mx.opens[0].sessionID != s.ID || mx.reads != 1 {
			t.Fatalf("background=%v: scans=%d opens=%+v", background, mx.reads, mx.opens)
		}
	}
}

type inspectedPaneMux struct{ countedPaneMux }

func (m *inspectedPaneMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: "tmux:fixture", Complete: true, Panes: m.Panes()}, nil
}

func TestAdoptedAttachmentUsesOnePaneSnapshot(t *testing.T) {
	home := isolate(t)
	cfg := loadConfig()
	dir := t.TempDir()
	pid := os.Getpid()
	started := live.ProcessStartedAt(pid)
	if started.IsZero() {
		t.Fatal("current process start time unavailable")
	}
	const id = "10000000-0000-4000-8000-000000000017"
	s := session.Session{Details: session.Details{ID: id, Harness: "claude", Dir: dir, Title: "project"}, Created: started.Add(time.Second)}
	mx := &inspectedPaneMux{}
	mx.panes = []mux.Pane{{
		ID: "%17", Locator: "fixture:0.1", Cmd: "claude", Cwd: dir, PID: pid,
		Location: mux.Location{Instance: "1:1", SessionID: "$0", WindowID: "@1", Window: s.Title},
	}}
	batch := service.OpenBatch{Config: cfg, Mux: mx, Sessions: []session.Session{s}}
	if got, err := batch.Target(s, ""); err != nil || got != "" {
		t.Fatalf("directory, time and title selected %q: %v", got, err)
	}
	inv, err := batch.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if len(inv.LiveSessions) != 1 || mx.reads != 1 {
		t.Fatalf("native bindings=%v after %d snapshots", inv.LiveSessions, mx.reads)
	}
	for key, p := range inv.LiveSessions {
		if !adopt.IsNativeID(key) || p.ID != "%17" {
			t.Fatalf("expected explicit native pane, got %q: %+v", key, p)
		}
	}

	// Only a new snapshot with the foreground client's registration links it.
	writeClaudeRegistration(t, home, id, pid, started)
	mux.IdentifyPanesForConfig(mx.panes, cfg)
	fresh := service.OpenBatch{Config: cfg, Mux: mx, Sessions: batch.Sessions}
	if got, err := fresh.Target(s, ""); err != nil || got != "%17" {
		t.Fatalf("registered client target=%q: %v", got, err)
	}
	if got, err := fresh.Target(s, "fixture:0.1"); err != nil || got != "" || mx.reads != 2 {
		t.Fatalf("excluded target=%q after %d snapshots: %v", got, mx.reads, err)
	}
}

func TestSessionWindowUsesNativeTargetAndExactTagPriority(t *testing.T) {
	for _, pane := range []mux.Pane{
		{ID: "%2", Window: "@1", Locator: "fixture:0.1", SessionID: "chat", Tag: "chat"},
		{ID: "workspace/terminal_7", Window: "workspace/0", Locator: "workspace:tab.7", SessionID: "chat", Tag: "chat"},
		{Window: "native-tab", Locator: "fixture:native-tab.0", SessionID: "chat", Tag: "chat"},
	} {
		t.Run(pane.Target(), func(t *testing.T) {
			s := session.Session{Details: session.Details{ID: "chat"}}
			mx := &countedPaneMux{recordingWindowMux: recordingWindowMux{panes: []mux.Pane{
				{ID: "%1", Locator: "fixture:0.0", SessionID: "chat"}, pane,
				{ID: "%3", Locator: "fixture:0.2", SessionID: "chat", Tag: "chat"},
			}}}
			batch := service.OpenBatch{Config: config.Default(), Mux: mx, Sessions: []session.Session{s}}
			if got, err := batch.Target(s, ""); err != nil || got != pane.Target() || mx.reads != 1 {
				t.Fatalf("attachment used %q after %d snapshots, want %q: %v", got, mx.reads, pane.Target(), err)
			}
			if got, err := batch.Target(s, pane.Target()); err != nil || got != "" {
				t.Fatalf("attachment focused its excluded target: %q: %v", got, err)
			}
		})
	}
}

func TestPickerRelinkCancellationAndChooserFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"empty selection", nil, -1},
		{"cancelled", context.Canceled, -1},
		{"chooser failed", errors.New("terminal read failed"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			expectExit(t, tc.want)
			local, remote := captureExec(t)
			a := App{mux: inactiveMux{}, find: scriptedFinder{dirErr: tc.err}, dirs: staticDirs{}}
			stderr := captureStderr(t, func() {
				a.act(nomuxChoice(session.Session{Details: session.Details{ID: "relink", Harness: "claude", Dir: filepath.Join(t.TempDir(), "missing")}}))
			})
			if len(*local) != 0 || len(*remote) != 0 || (stderr != "") != (tc.want == 1) {
				t.Fatalf("local=%v remote=%v stderr=%q", *local, *remote, stderr)
			}
		})
	}
}

func TestPickerFailedSelectionContinuesBatch(t *testing.T) {
	isolate(t)
	expectExit(t, 1)
	local, remote := captureExec(t)
	choice := nomuxChoice(session.Session{Details: session.Details{ID: "failed", Harness: "missing"}}, session.Session{Details: session.Details{ID: "available", Harness: "claude"}})
	var stderr string
	stdout := captureStdout(t, func() { stderr = captureStderr(t, func() { App{mux: inactiveMux{}}.act(choice) }) })
	if len(*local) != 0 || len(*remote) != 0 || !strings.Contains(stdout, "available") || !strings.Contains(stderr, "failed: attach: harness has no resume command") {
		t.Fatalf("local=%v remote=%v stdout=%q stderr=%q", *local, *remote, stdout, stderr)
	}
}
