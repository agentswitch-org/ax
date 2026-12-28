package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
)

func TestPickerRemoteRenameUsesOnlyTheConfiguredOwner(t *testing.T) {
	if log := os.Getenv("AX_TEST_RENAME_LOG"); log != "" {
		args := os.Args[slices.Index(os.Args, "--")+1:]
		if err := os.WriteFile(log, []byte(strings.Join(args, "\n")), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	isolatedStatusCfg(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "rename")
	t.Setenv("AX_TEST_RENAME_LOG", log)
	transport := testcmd.Arg(exe) + " -test.run=^TestPickerRemoteRenameUsesOnlyTheConfiguredOwner$ --"
	cfg := fmt.Sprintf("[[host]]\nname = 'peer'\ntransport = %q\nraw_argv = true\nax = 'peer-ax'\n", transport)
	if err := os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Name: "peer", Transport: transport, RawArgv: true, Ax: "peer-ax"}
	changed := h
	changed.Ax = "other-ax"
	for _, tc := range []struct {
		host     config.Host
		id, name string
	}{{changed, "same", "test"}, {h, "-flag", "test"}, {h, "peer/same", "test"}, {h, "same", "bad\nname"}} {
		if err := renameRemoteSession(tc.host, tc.id, tc.name); err == nil {
			t.Fatalf("accepted invalid rename: %+v", tc)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatal("invalid rename invoked transport")
	}
	const name = "--host=other O'Brien / review"
	if err := renameRemoteSession(h, "same", name); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(log); err != nil || string(b) != "peer-ax\ntag\nsame\n--name="+name {
		t.Fatalf("wrong rename command: %q, %v", b, err)
	}
}

func TestRemoteOutputBoundsCommandsAndPreservesFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX transport fixture")
	}
	for _, tc := range []struct {
		name, script string
		code         int
		timeout      bool
	}{
		{"output", "printf '%s\\n' \"$@\"; printf 'fixture warning' >&2", 0, false},
		{"failure", "printf 'fixture failure' >&2; exit 127", 127, false},
		{"timeout", "exec sleep 30", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "transport")
			if err := os.WriteFile(file, []byte(tc.script), 0600); err != nil {
				t.Fatal(err)
			}
			h := config.Host{Name: "fixture", Transport: "/bin/sh " + file, RawArgv: true}
			limit := 2 * time.Second
			if tc.timeout {
				limit = 50 * time.Millisecond
			}
			start := time.Now()
			out, err := remoteOutput(h, limit, "preview", "literal '; $(not-a-command)")
			switch {
			case tc.timeout:
				if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
					t.Fatalf("timeout: elapsed=%v err=%v", time.Since(start), err)
				}
			case tc.code != 0:
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != tc.code || !strings.Contains(err.Error(), "fixture failure") {
					t.Fatalf("lost exit status or stderr: %v", err)
				}
			default:
				if err != nil || string(out) != "ax\npreview\nliteral '; $(not-a-command)\n" {
					t.Fatalf("stdout=%q err=%v", out, err)
				}
			}
		})
	}
	if _, err := remoteOutput(config.Host{Name: "fixture"}, time.Second, "preview"); err == nil {
		t.Fatal("empty transport succeeded")
	}
}

func TestCommandsRejectInvalidConfig(t *testing.T) {
	if os.Getenv("AX_TEST_BAD_CONFIG") == "1" {
		App{}.Metrics(nil)
		return
	}
	isolate(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[[invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)
	t.Setenv("AX_TEST_BAD_CONFIG", "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(exe, "-test.run=^TestCommandsRejectInvalidConfig$").CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "ax:") {
		t.Fatalf("invalid config was ignored: output=%q err=%v", out, err)
	}
}

func writeTestHostConfig(t *testing.T, home, name, transport, shell string) {
	t.Helper()
	cfgDir := filepath.Join(home, "cfg", "ax")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	toml := "[[host]]\nname = " + strconv.Quote(name) + "\ntransport = " + strconv.Quote(transport) + "\n"
	if shell != "" {
		toml += "shell = " + strconv.Quote(shell) + "\n"
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stubRemoteCommand(t *testing.T, fn remoteCommandFunc) {
	t.Helper()
	orig := runRemoteCommand
	runRemoteCommand = fn
	t.Cleanup(func() { runRemoteCommand = orig })
}

func TestDehost(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantHost string
		wantRest []string
	}{
		{"explicit --host consumed", []string{"--host", "box01", "abc", "hello"}, "box01", []string{"abc", "hello"}},
		{"host/id qualifier split", []string{"box01/abc", "hello"}, "box01", []string{"abc", "hello"}},
		{"bare local id untouched", []string{"abc", "hello"}, "", []string{"abc", "hello"}},
		{"no args is local", nil, "", []string{}},

		{"--run R with no id does not route", []string{"--run", "R"}, "", []string{"--run", "R"}},

		{"both --host and host/id resolve consistently", []string{"--host", "box01", "box01/abc"}, "box01", []string{"abc"}},

		{"only first positional is split", []string{"box01/abc", "a/b"}, "box01", []string{"abc", "a/b"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, rest := dehost(tc.args)
			if host != tc.wantHost {
				t.Errorf("host = %q, want %q", host, tc.wantHost)
			}
			if !reflect.DeepEqual(rest, tc.wantRest) {
				t.Errorf("rest = %#v, want %#v", rest, tc.wantRest)
			}
		})
	}
}

func TestRemoteArgv(t *testing.T) {
	t.Run("one-shot ssh: -t stripped, BatchMode+ConnectTimeout injected", func(t *testing.T) {
		h := config.Host{Name: "vm", Transport: "ssh -t vm"}
		argv, err := remoteArgv(h, "result", []string{"abc"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if argv[0] != "ssh" {
			t.Fatalf("prog = %q, want ssh", argv[0])
		}
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, " -t ") || slices.Contains(argv, "-t") {
			t.Fatalf("pty -t not stripped: %v", argv)
		}
		if !slices.Contains(argv, "BatchMode=yes") || !slices.Contains(argv, "ConnectTimeout=8") {
			t.Fatalf("one-shot ssh missing fail-fast opts: %v", argv)
		}

		if want := []string{"'ax'", "'result'", "'abc'"}; !reflect.DeepEqual(argv[len(argv)-3:], want) {
			t.Fatalf("tail = %v, want %v", argv[len(argv)-3:], want)
		}
	})

	t.Run("-tt stripped too", func(t *testing.T) {
		h := config.Host{Name: "vm", Transport: "ssh -tt vm"}
		argv, err := remoteArgv(h, "kill", []string{"abc"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(argv, "-tt") || slices.Contains(argv, "-t") {
			t.Fatalf("pty not stripped: %v", argv)
		}
	})

	t.Run("streaming ssh: -t stripped, no ssh opts injected", func(t *testing.T) {
		h := config.Host{Name: "vm", Transport: "ssh -t vm"}
		argv, err := remoteArgv(h, "wait", []string{"abc"}, true)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(argv, "-t") {
			t.Fatalf("pty -t not stripped for streaming: %v", argv)
		}
		if slices.Contains(argv, "BatchMode=yes") || slices.Contains(argv, "ConnectTimeout=8") {
			t.Fatalf("streaming verb must run unbounded, no BatchMode/ConnectTimeout: %v", argv)
		}
	})

	t.Run("raw_argv: no ssh opts, verbatim args", func(t *testing.T) {
		h := config.Host{Name: "pod", Transport: "kubectl exec pod --", RawArgv: true}
		argv, err := remoteArgv(h, "tag", []string{"x=y'z"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(argv, "BatchMode=yes") || slices.Contains(argv, "ConnectTimeout=8") {
			t.Fatalf("raw_argv must not get ssh opts: %v", argv)
		}
		if argv[len(argv)-1] != "x=y'z" {
			t.Fatalf("raw_argv altered arg: %q", argv[len(argv)-1])
		}
	})

	for _, verb := range []string{"tag", "archive", "unarchive", "kill", "convert", "move"} {
		argv, err := remoteArgv(config.Host{Name: "box", Transport: "ssh box", Shell: "posix"}, verb, []string{"s1"}, false)
		if err != nil || !strings.Contains(strings.Join(argv, " "), "AX_ORIGIN_CLIENT=ssh:") {
			t.Errorf("%s missing peer-policy marker: %v %v", verb, argv, err)
		}
	}

	t.Run("pwsh host quotes per shell", func(t *testing.T) {
		h := config.Host{Name: "box01", Transport: "ssh -t box01", Shell: "pwsh"}
		argv, err := remoteArgv(h, "send", []string{"abc", "o'brien"}, false)
		if err != nil {
			t.Fatal(err)
		}
		last := argv[len(argv)-1]
		if strings.Contains(last, `'\''`) {
			t.Fatalf("pwsh host used POSIX escaping: %q", last)
		}
		if last != "'o''brien'" {
			t.Fatalf("pwsh quoting = %q, want doubled-quote form", last)
		}
	})

	t.Run("user-set ConnectTimeout is not doubled", func(t *testing.T) {
		h := config.Host{Name: "vm", Transport: "ssh -o ConnectTimeout=3 vm"}
		argv, err := remoteArgv(h, "result", []string{"abc"}, false)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(strings.Join(argv, " "), "ConnectTimeout=") != 1 {
			t.Fatalf("ConnectTimeout doubled: %v", argv)
		}
		if !slices.Contains(argv, "BatchMode=yes") {
			t.Fatalf("BatchMode still expected: %v", argv)
		}
	})
}

func TestLookupHost(t *testing.T) {
	home := isolate(t)
	writeTestHostConfig(t, home, "box01", "ssh -t box01", "pwsh")
	h := lookupHost("box01")
	if h.Name != "box01" || h.Shell != "pwsh" || h.Transport != "ssh -t box01" {
		t.Fatalf("lookupHost returned %#v", h)
	}
}

func TestTransportKeepsNonSSHPTYArguments(t *testing.T) {
	for _, host := range []config.Host{
		{Name: "fixture", Transport: "bridge -t -tt fixture"},
		{Name: "fixture", Transport: "ssh -t -tt fixture", RawArgv: true},
	} {
		for _, mode := range []transportMode{transportRead, transportStream, transportInteractive} {
			argv, err := transportArgv(host, mode, "list")
			if err != nil || !slices.Equal(argv[:4], strings.Fields(host.Transport)) {
				t.Fatalf("transport=%+v mode=%v: argv=%q err=%v", host, mode, argv, err)
			}
		}
	}
}

func TestMalformedTransportStopsBeforeLaunch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX quote validation")
	}
	isolate(t)
	writeAppCfg(t, "[[host]]\nname='fixture'\ntransport=\"ssh 'unfinished\"\nshell='posix'\n")
	stubRemoteCommand(t, func(context.Context, string, []string) error { t.Fatal("invalid transport executed"); return nil })
	stderr := captureStderr(t, func() {
		if code := remoteVerbExitCode(nil, "list", "fixture", nil, false); code != 255 {
			t.Fatalf("invalid transport exit code = %d", code)
		}
	})
	if !strings.Contains(stderr, "transport for fixture") {
		t.Fatalf("missing configuration error: %q", stderr)
	}
	_, remote := captureExec(t)
	old := exitFn
	code := 0
	exitFn = func(value int) { code = value }
	t.Cleanup(func() { exitFn = old })
	captureStderr(t, func() { App{mux: inactiveMux{}}.Attach([]string{"fixture/session"}) })
	if code != 1 || len(*remote) != 0 {
		t.Fatalf("invalid attach: exit=%d launched=%q", code, *remote)
	}
	host := config.Host{Name: "fixture", Transport: "ssh 'unfinished", Shell: "posix"}
	choice := nomuxChoice(session.Session{Details: session.Details{ID: "session", Harness: "codex"}, Host: host.Name})
	choice.Config.Hosts = []config.Host{host}
	code = 0
	captureStderr(t, func() { App{mux: inactiveMux{}}.act(choice) })
	if code != 1 || len(*remote) != 0 || !meta.OpenedAt("fixture/session").IsZero() {
		t.Fatal("invalid picker attach launched or recorded opened timestamp")
	}
	for _, setting := range []string{`"" -c`, `sh 'unfinished`} {
		if _, err := configuredNativeArgv([]string{"fixture"}, setting); err == nil {
			t.Fatalf("invalid shell %q accepted", setting)
		}
	}
}
