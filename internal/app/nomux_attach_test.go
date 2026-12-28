package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type inactiveMux struct{ mux.Multiplexer }

func (inactiveMux) Active() bool     { return false }
func (inactiveMux) HasWindows() bool { return false }

type activeMux struct{ mux.Multiplexer }

func (activeMux) Active() bool     { return true }
func (activeMux) HasWindows() bool { return false }

type openCall struct {
	dir, title, cmd, sessionID, target string
	focus                              bool
}

type recordingActiveMux struct {
	mux.Multiplexer
	opens []openCall
}

func (m *recordingActiveMux) Active() bool     { return true }
func (m *recordingActiveMux) HasWindows() bool { return false }

func (m *recordingActiveMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	m.opens = append(m.opens, openCall{dir: dir, title: title, cmd: cmd, sessionID: sessionID, target: target, focus: focus})
	return nil
}

type scriptedFinder struct {
	finder.Finder
	chooseItem string
	dir        string
	dirErr     error
}

func (f scriptedFinder) Choose(string, string, []string, []string) (string, string, error) {
	return f.chooseItem, "", nil
}

func (f scriptedFinder) ChooseDir(string, string, func(string) []string, []string) (string, string, error) {
	return f.dir, "", f.dirErr
}

type staticDirs []string

func (d staticDirs) Candidates() []string { return append([]string(nil), d...) }

func writeProcessMuxCfg(t *testing.T) {
	t.Helper()
	writeAppCfg(t, "mux = \"process\"\n")
}

func writeProcessMuxCfgWithClaudeArgs(t *testing.T) {
	t.Helper()
	writeAppCfg(t, "mux = \"process\"\n\n[[harness]]\nname = \"claude\"\nargs = \"--dangerously-skip-permissions\"\n")
}

func writeAppCfg(t *testing.T, body string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
}

func TestProcessBackendSingleLocalExecsIntoHarness(t *testing.T) {
	writeProcessMuxCfg(t)
	local, remote := captureExec(t)
	a := App{mux: activeMux{}}

	a.act(nomuxChoice(session.Session{Details: session.Details{ID: "abc", Harness: "claude", Dir: ""}}))

	if len(*remote) != 0 {
		t.Fatalf("local session must not route to the remote attach path, got %v", *remote)
	}
	if len(*local) != 1 {
		t.Fatalf("process-backend single local pick must exec into the harness exactly once, got %d", len(*local))
	}
	id, cmd, _ := strings.Cut((*local)[0], "\x00")
	if id != "abc" {
		t.Errorf("execHeld got id %q, want abc", id)
	}
	if !strings.Contains(cmd, "claude --resume 'abc'") {
		t.Errorf("execHeld got resume cmd %q, want the claude resume for abc", cmd)
	}
}

func TestProcessBackendPickerNewExecsIntoHarness(t *testing.T) {
	for _, tc := range []struct {
		name     string
		choice   finder.Choice
		wantArgs bool
	}{
		{name: "new", choice: finder.Choice{New: true}},
		{name: "new args", choice: finder.Choice{NewArgs: true}, wantArgs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeProcessMuxCfgWithClaudeArgs(t)
			cwd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chdir(cwd) })
			dir := t.TempDir()
			held, adopt, remoteNew := captureNewExec(t)
			m := &recordingActiveMux{}
			a := App{mux: m, find: scriptedFinder{chooseItem: "claude", dir: dir}, dirs: staticDirs{dir}}

			a.act(tc.choice)

			if len(m.opens) != 0 {
				t.Fatalf("process-backend %s must not call mux.Open, got %v", tc.name, m.opens)
			}
			if len(*adopt) != 0 || len(*remoteNew) != 0 {
				t.Fatalf("local %s must only use execHeld, got adopt=%v remoteNew=%v", tc.name, *adopt, *remoteNew)
			}
			if len(*held) != 1 {
				t.Fatalf("process-backend %s must exec into the new harness exactly once, got %d", tc.name, len(*held))
			}
			id, cmd, _ := strings.Cut((*held)[0], "\x00")
			if id == "" {
				t.Errorf("%s execHeld got empty id", tc.name)
			}
			if !strings.Contains(cmd, "--session-id") || !strings.Contains(cmd, "claude") {
				t.Errorf("%s execHeld got launch cmd %q, want a claude new-session launch", tc.name, cmd)
			}
			if gotArgs := strings.Contains(cmd, "--dangerously-skip-permissions"); gotArgs != tc.wantArgs {
				t.Errorf("%s launch args presence = %v, want %v in %q", tc.name, gotArgs, tc.wantArgs, cmd)
			}
			if got, _ := os.Getwd(); !sameDir(t, got, dir) {
				t.Errorf("%s must chdir before exec, got cwd %q want %q", tc.name, got, dir)
			}
		})
	}
}

func TestProcessBackendRemoteNewExecsTransport(t *testing.T) {
	for _, tc := range []struct {
		name     string
		choice   finder.Choice
		wantArgs bool
	}{
		{name: "new", choice: finder.Choice{New: true}},
		{name: "new args", choice: finder.Choice{NewArgs: true}, wantArgs: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeProcessMuxCfg(t)
			held, adopt, remoteNew := captureNewExec(t)
			m := &recordingActiveMux{}
			a := App{mux: m, find: scriptedFinder{chooseItem: "box"}}
			tc.choice.Config = config.Config{
				Hosts: []config.Host{{Name: "box", Transport: "ssh -t box", Ax: "ax"}},
			}
			tc.choice.Hosts = []view.HostStatus{
				{Name: "local", State: view.HostLocal},
				{Name: "box", State: view.HostOnline},
			}

			a.act(tc.choice)

			if len(m.opens) != 0 {
				t.Fatalf("process-backend remote %s must not call mux.Open, got %v", tc.name, m.opens)
			}
			if len(*held) != 0 || len(*adopt) != 0 {
				t.Fatalf("remote %s must not use local new exec paths, got held=%v adopt=%v", tc.name, *held, *adopt)
			}
			if len(*remoteNew) != 1 {
				t.Fatalf("process-backend remote %s must exec remote new exactly once, got %d", tc.name, len(*remoteNew))
			}
			cmd := (*remoteNew)[0]
			if !shellCommandHasArg(cmd, "ssh") || !strings.Contains(cmd, "new") || !strings.Contains(cmd, "box") {
				t.Errorf("remote %s cmd %q, want an ssh transport running `ax new`", tc.name, cmd)
			}
			if gotArgs := strings.Contains(cmd, "--with-args"); gotArgs != tc.wantArgs {
				t.Errorf("remote %s with-args presence = %v, want %v in %q", tc.name, gotArgs, tc.wantArgs, cmd)
			}
		})
	}
}

func captureExec(t *testing.T) (local *[]string, remote *[]string) {
	t.Helper()
	var l, r []string
	origHeld, origRemote := execSessionFn, execRemoteAttachFn
	execSessionFn = func(h config.Harness, s session.Session, override *string) error {
		l = append(l, s.ID+"\x00"+resumeCmd(h, s, override))
		return nil
	}
	execRemoteAttachFn = func(cmd string) { r = append(r, cmd) }
	t.Cleanup(func() { execSessionFn, execRemoteAttachFn = origHeld, origRemote })
	return &l, &r
}

func captureNewExec(t *testing.T) (held *[]string, adopt *[]string, remoteNew *[]string) {
	t.Helper()
	var h, a, r []string
	origNative, origRemoteNew := execNativeFn, execRemoteNewFn
	execNativeFn = func(id string, plan nativeCommand) error {
		h = append(h, id+"\x00"+nativeCommandText(t, plan.Argv))
		if err := os.Chdir(plan.Dir); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	execRemoteNewFn = func(cmd string) { r = append(r, cmd) }
	t.Cleanup(func() {
		execNativeFn, execRemoteNewFn = origNative, origRemoteNew
	})
	return &h, &a, &r
}

func nomuxChoice(picked ...session.Session) finder.Choice {
	return finder.Choice{
		Picked: picked,
		Config: config.Config{Harnesses: []config.Harness{claudeHarness()}},
	}
}

func sameDir(t *testing.T, got, want string) bool {
	t.Helper()
	g, err := filepath.EvalSymlinks(got)
	if err != nil {
		t.Fatal(err)
	}
	w, err := filepath.EvalSymlinks(want)
	if err != nil {
		t.Fatal(err)
	}
	return g == w
}

func TestNoMuxSingleLocalExecsIntoHarness(t *testing.T) {
	local, remote := captureExec(t)
	a := App{mux: inactiveMux{}}

	a.act(nomuxChoice(session.Session{Details: session.Details{ID: "abc", Harness: "claude", Dir: ""}}))

	if len(*remote) != 0 {
		t.Fatalf("local session must not route to the remote attach path, got %v", *remote)
	}
	if len(*local) != 1 {
		t.Fatalf("single local no-mux pick must exec into the harness exactly once, got %d", len(*local))
	}
	id, cmd, _ := strings.Cut((*local)[0], "\x00")
	if id != "abc" {
		t.Errorf("execHeld got id %q, want abc", id)
	}
	if !strings.Contains(cmd, "claude --resume 'abc'") {
		t.Errorf("execHeld got resume cmd %q, want the claude resume for abc", cmd)
	}
}

func TestNoMuxSingleRemoteExecsRemoteAttach(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"box\"\ntransport = \"ssh -t box\"\nax = \"ax\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	local, remote := captureExec(t)
	a := App{mux: inactiveMux{}}

	c := nomuxChoice(session.Session{Details: session.Details{ID: "r1", Harness: "claude"}, Host: "box"})
	c.Config.Hosts = []config.Host{{Name: "box", Transport: "ssh -t box", Ax: "ax"}}
	a.act(c)
	if meta.OpenedAt("box/r1").IsZero() || !meta.OpenedAt("r1").IsZero() {
		t.Fatal("remote opening not recorded under its host-qualified identity")
	}

	if len(*local) != 0 {
		t.Fatalf("remote session must not route to the local exec path, got %v", *local)
	}
	if len(*remote) != 1 {
		t.Fatalf("single remote no-mux pick must exec the remote attach exactly once, got %d", len(*remote))
	}
	if got := (*remote)[0]; !shellCommandHasArg(got, "ssh") || !strings.Contains(got, "attach") || !strings.Contains(got, "box") {
		t.Errorf("remote attach cmd %q, want an ssh transport running `ax attach`", got)
	}
}

func TestNoMuxMultiStillPrints(t *testing.T) {
	local, remote := captureExec(t)
	a := App{mux: inactiveMux{}}

	out := captureStdout(t, func() {
		a.act(nomuxChoice(
			session.Session{Details: session.Details{ID: "one", Harness: "claude"}},
			session.Session{Details: session.Details{ID: "two", Harness: "claude"}},
		))
	})

	if len(*local) != 0 || len(*remote) != 0 {
		t.Fatalf("multi no-mux pick must exec nothing, got local=%v remote=%v", *local, *remote)
	}
	for _, id := range []string{"one", "two"} {
		want := "claude --resume '" + id + "'"
		if broker.Available() {
			want = nativeShellCommand(attachArgs(id, new(string), self()))
		}
		if !strings.Contains(out, want) {
			t.Errorf("missing %s in:\n%s", want, out)
		}
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		io.Copy(&buf, r)
		done <- buf.String()
	}()
	fn()
	w.Close()
	os.Stdout = orig
	return <-done
}

type subdirPromptFinder struct {
	finder.Finder
	dir, text string
	err       error
}

func (f subdirPromptFinder) ChooseDir(string, string, func(string) []string, []string) (string, string, error) {
	return f.dir, "ctrl-n", nil
}

func (f subdirPromptFinder) Prompt(string, string) (string, error) { return f.text, f.err }

func TestNewSubdirectoryPromptControlsLaunch(t *testing.T) {
	for _, tc := range []struct {
		name, text, child string
		err               error
		exit, launches    int
	}{
		{name: "cancel", err: context.Canceled},
		{name: "terminal failure", err: errors.New("fixture terminal unavailable"), exit: 1},
		{name: "blank accepted", launches: 1},
		{name: "new directory", text: "  project 界  ", child: "project 界", launches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeAppCfg(t, "offline=true\nauto_stores=false\nmux=\"none\"\n")
			dir := t.TempDir()
			var plans []nativeCommand
			exited := 0
			oldNative, oldExit := execNativeFn, exitFn
			execNativeFn = func(_ string, plan nativeCommand) error { plans = append(plans, plan); return nil }
			exitFn = func(code int) { exited = code }
			t.Cleanup(func() { execNativeFn, exitFn = oldNative, oldExit })
			a := App{mux: inactiveMux{}, dirs: staticDirs{dir}, find: subdirPromptFinder{dir: dir, text: tc.text, err: tc.err}}
			stderr := captureStderr(t, func() { a.New("claude", false, nil) })
			if len(plans) != tc.launches || exited != tc.exit {
				t.Fatalf("launches=%d exit=%d stderr=%q", len(plans), exited, stderr)
			}
			if tc.exit == 1 && !strings.Contains(stderr, tc.err.Error()) || tc.exit == 0 && stderr != "" {
				t.Fatalf("stderr=%q", stderr)
			}
			if len(plans) > 0 && plans[0].Dir != filepath.Join(dir, tc.child) {
				t.Fatalf("launch directory=%q", plans[0].Dir)
			}
		})
	}
}

type failedChooser struct {
	finder.Finder
	err error
}

func (f failedChooser) Choose(string, string, []string, []string) (string, string, error) {
	return "", "", f.err
}

func (f failedChooser) ChooseDir(string, string, func(string) []string, []string) (string, string, error) {
	return "", "", f.err
}

func TestNewFailuresExitWithoutLaunching(t *testing.T) {
	for _, stage := range []string{"harness", "choose harness", "choose directory", "make directory", "launch", "shell", "window", "native"} {
		t.Run(stage, func(t *testing.T) {
			isolate(t)
			dir := t.TempDir()
			name, body := "fixture", "offline=true\nauto_stores=false\nmux='none'\n"
			failure := errors.New("fixture unavailable")
			mx := &recordingWindowMux{}
			a := App{mux: mx, dirs: staticDirs{dir}, find: scriptedFinder{dir: dir}}
			switch stage {
			case "harness":
				name = "missing"
			case "choose harness":
				name, a.find = "", failedChooser{err: failure}
			case "choose directory":
				a.find = failedChooser{err: failure}
			case "make directory":
				if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				a.find = subdirPromptFinder{dir: dir, text: "file/child"}
			case "shell":
				body += "shell='\"\"'\n"
			case "window":
				mx.openErr = failure
			case "native":
				a.mux = inactiveMux{}
			}
			body += "[[harness]]\nname='fixture'\n"
			if stage != "launch" {
				body += "launch_argv=['fixture-cli']\n"
			}
			writeAppCfg(t, body)
			oldNative, oldExit := execNativeFn, exitFn
			calls, exit := 0, 0
			execNativeFn = func(string, nativeCommand) error { calls++; return failure }
			exitFn = func(code int) { exit = code }
			t.Cleanup(func() { execNativeFn, exitFn = oldNative, oldExit })
			stderr := captureStderr(t, func() { a.New(name, false, nil) })
			wantCalls, wantWindows := 0, 0
			if stage == "native" {
				wantCalls = 1
			}
			if stage == "window" {
				wantWindows = 1
			}
			if exit != 1 || calls != wantCalls || len(mx.opens) != wantWindows || !strings.Contains(stderr, "ax:") {
				t.Fatalf("exit=%d native calls=%d windows=%d stderr=%q", exit, calls, len(mx.opens), stderr)
			}
		})
	}
}

func TestNewSelectionCancellationAndTargetErrors(t *testing.T) {
	for _, stage := range []string{"harness", "directory", "target", "target canceled", "target unavailable", "transport"} {
		t.Run(stage, func(t *testing.T) {
			isolate(t)
			writeAppCfg(t, "offline=true\nauto_stores=false\nmux='none'\n")
			mx := &recordingWindowMux{}
			a := App{mux: mx, dirs: staticDirs{}, find: failedChooser{}}
			wantExit := 0
			switch stage {
			case "target canceled":
				a.find = failedChooser{err: context.Canceled}
			case "target unavailable":
				a.find = failedChooser{err: errors.New("fixture terminal unavailable")}
				wantExit = 1
			case "transport":
				a.find = scriptedFinder{chooseItem: "fixture"}
				wantExit = 1
			}
			oldNative, oldRemote, oldExit := execNativeFn, execRemoteNewFn, exitFn
			calls, exit := 0, 0
			execNativeFn = func(string, nativeCommand) error { calls++; return nil }
			execRemoteNewFn = func(string) { calls++ }
			exitFn = func(code int) { exit = code }
			t.Cleanup(func() { execNativeFn, execRemoteNewFn, exitFn = oldNative, oldRemote, oldExit })
			stderr := captureStderr(t, func() {
				switch stage {
				case "harness":
					a.New("", false, nil)
				case "directory":
					a.New("claude", false, nil)
				default:
					reportLaunchError(a.act(finder.Choice{
						New: true, Hosts: []view.HostStatus{{Name: "local", State: view.HostLocal}, {Name: "fixture", State: view.HostOnline}},
						Config: config.Config{Hosts: []config.Host{{Name: "fixture", Transport: `""`}}},
					}))
				}
			})
			if calls != 0 || len(mx.opens) != 0 || exit != wantExit || (stderr != "") != (wantExit != 0) {
				t.Fatalf("exit=%d native calls=%d windows=%d stderr=%q", exit, calls, len(mx.opens), stderr)
			}
		})
	}
}
