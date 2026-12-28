package app

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestInteractiveTransportAllocatesSSHPTY(t *testing.T) {
	for _, tc := range []struct {
		transport string
		raw       bool
		want      string
	}{
		{"ssh fixture", false, "ssh -t fixture"},
		{"ssh -tt fixture", false, "ssh -tt fixture"},
		{"kubectl exec -it fixture --", true, "kubectl exec -it fixture --"},
	} {
		got, err := transportArgv(config.Host{Transport: tc.transport, RawArgv: tc.raw}, transportInteractive)
		if err != nil {
			t.Fatal(err)
		}
		if prefix := strings.Join(got[:len(got)-1], " "); prefix != tc.want {
			t.Fatalf("transport %q = %q", tc.transport, prefix)
		}
	}
}

func TestRemoteAttachUsesConfiguredHostAndLiteralArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX transport fixture")
	}
	root := t.TempDir()
	transport := filepath.Join(root, "transport")
	owner := filepath.Join(root, "owner ax")
	if err := os.WriteFile(transport, []byte("#!/bin/sh\nshift\nexec /bin/sh -c \"$*\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(owner, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h := config.Host{Transport: transport + " fixture", Ax: owner, Shell: "posix"}
	args := "--flag 'literal' ; $(do-not-run)"
	cmd, err := remoteInteractiveCommand(h, attachArgs("session ' ; $(literal)", &args)...)
	if err != nil {
		t.Fatal(err)
	}
	out, err := shell.Command(cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("transport: %v: %s", err, out)
	}
	want := []string{"attach", "session ' ; $(literal)", "--args", args}
	if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); !reflect.DeepEqual(got, want) {
		t.Fatalf("remote args = %q, want %q", got, want)
	}
	cfg := "[[host]]\nname='fixture'\ntransport='ssh fixture'\nshell='posix'\n"
	writeAppCfg(t, cfg)
	old := execRemoteAttachFn
	defer func() { execRemoteAttachFn = old }()
	calls := 0
	execRemoteAttachFn = func(cmd string) {
		calls++
		if !strings.Contains(cmd, "attach") || !strings.Contains(cmd, "literal-id") {
			t.Fatalf("host-qualified attach: %s", cmd)
		}
	}
	App{mux: inactiveMux{}}.Attach([]string{"fixture/literal-id"})
	if calls != 1 {
		t.Fatalf("remote attach calls = %d", calls)
	}
}

func TestNativeShellSettingIsExplicit(t *testing.T) {
	argv := []string{"harness", "space and ; data"}
	if got, err := configuredNativeArgv(argv, ""); err != nil || !reflect.DeepEqual(got, argv) {
		t.Fatalf("default unexpectedly adds shell: %q", got)
	}
	got, err := configuredNativeArgv(argv, "sh -c")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != "sh" || got[1] != "-c" || !strings.Contains(got[2], shell.Quote(argv[1])) {
		t.Fatalf("explicit shell lost literal argv: %q", got)
	}
}

func TestNativeWindowCarriesPickerConfigAndStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX window fixture")
	}
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("AX_CONFIG", "config.toml")
	t.Setenv("HOME", root)
	t.Setenv("CODEX_HOME", filepath.Join(root, "account"))
	t.Setenv("PI_CODING_AGENT_DIR", "")
	os.Unsetenv("PI_CODING_AGENT_DIR")
	argv := []string{"/bin/sh", "-c", `printf '%s\n' "$AX_CONFIG" "$HOME" "$CODEX_HOME" "${PI_CODING_AGENT_DIR-unset}"`}
	rendered, err := nativeWindowCommand(argv, "")
	if err != nil {
		t.Fatal(err)
	}
	cmd := shell.Command(rendered)
	cmd.Env = shell.MergeEnv(os.Environ(), []string{"HOME=wrong-server-home", "CODEX_HOME=wrong-server-store", "PI_CODING_AGENT_DIR=stale-server-store"})
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("window command: %v: %s", err, out)
	}
	want := strings.Join([]string{filepath.Join(root, "config.toml"), root, filepath.Join(root, "account"), "unset", ""}, "\n")
	if string(out) != want {
		t.Fatalf("window context = %q, want %q", out, want)
	}
}

func TestNativeWindowSessionIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("AX_SESSION_ID", "stale-parent")
	for _, id := range []string{"", "created-session"} {
		command, err := nativeWindowCommand([]string{"/bin/sh", "-c", `printf '%s' "${AX_SESSION_ID-unset}"`}, id)
		if err != nil {
			t.Fatal(err)
		}
		out, err := shell.Command(command).CombinedOutput()
		want := id
		if want == "" {
			want = "unset"
		}
		if err != nil || string(out) != want {
			t.Fatalf("session %q: identity=%q err=%v", id, out, err)
		}
	}
}

func TestQuotedCommandPrefixesExecuteLiteralArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable fixtures")
	}
	root := t.TempDir()
	transport := filepath.Join(root, "transport with spaces")
	if err := os.WriteFile(transport, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{"preview", "literal '; $(do-not-run) 界"}
	host := config.Host{Name: "fixture", Transport: shell.QuotePosix(transport) + " 'option with spaces'", RawArgv: true}
	t.Run("remote read", func(t *testing.T) {
		out, err := remoteOutput(host, time.Second, args...)
		want := strings.Join(append([]string{"option with spaces", "ax"}, args...), "\n") + "\n"
		if err != nil || string(out) != want {
			t.Fatalf("remote prefix lost arguments: %q, %v; want %q", out, err, want)
		}
	})
	t.Run("interactive remote", func(t *testing.T) {
		command, err := remoteInteractiveCommand(host, args...)
		if err != nil {
			t.Fatal(err)
		}
		out, err := shell.Command(command).CombinedOutput()
		want := strings.Join(append([]string{"option with spaces", "ax"}, args...), "\n") + "\n"
		if err != nil || string(out) != want {
			t.Fatalf("interactive prefix lost arguments: %q, %v; want %q", out, err, want)
		}
	})
	t.Run("configured shell", func(t *testing.T) {
		path := filepath.Join(root, "shell with spaces")
		if err := os.Symlink("/bin/sh", path); err != nil {
			t.Fatal(err)
		}
		argv, err := configuredNativeArgv([]string{transport, "literal ; $(do-not-run) 界"}, shell.QuotePosix(path)+" -c")
		if err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		if err != nil || string(out) != "literal ; $(do-not-run) 界\n" {
			t.Fatalf("configured shell lost arguments: %q, %v", out, err)
		}
	})
}

func TestQuotedSSHOptionsSurviveTransportModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX prefix quoting")
	}
	host := config.Host{Name: "fixture", Transport: `"/opt/tool bin/ssh" -o 'ProxyCommand=bridge --label "with spaces"' -i 'key with spaces' fixture`, Shell: "posix"}
	for _, mode := range []transportMode{transportRead, transportStream, transportInteractive} {
		got, err := transportArgv(host, mode, "attach", "literal id")
		prefix := []string{"/opt/tool bin/ssh"}
		if mode == transportRead {
			prefix = append(prefix, "-o", "BatchMode=yes", "-o", "ConnectTimeout=8")
		}
		if mode == transportInteractive {
			prefix = append(prefix, "-t")
		}
		want := append(prefix, "-o", `ProxyCommand=bridge --label "with spaces"`, "-i", "key with spaces", "fixture", "env AX_ORIGIN_CLIENT=ssh:peer 'ax'", "'attach'", "'literal id'")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("mode %v: argv=%q err=%v, want %q", mode, got, err, want)
		}
	}
}

func TestRemoteNewReportsWindowFailure(t *testing.T) {
	mx := &recordingWindowMux{openErr: errors.New("window fixture failed")}
	a := App{mux: mx, find: scriptedFinder{chooseItem: "fixture"}}
	err := a.act(finder.Choice{
		NewArgs: true,
		Hosts:   []view.HostStatus{{Name: "local", State: view.HostLocal}, {Name: "fixture", State: view.HostOnline}},
		Config:  config.Config{Hosts: []config.Host{{Name: "fixture", Transport: "ssh fixture", Shell: "posix"}}},
	})
	if !errors.Is(err, mx.openErr) || len(mx.opens) != 1 || !strings.Contains(mx.opens[0].cmd, "--with-args") || !strings.Contains(mx.opens[0].cmd, "Press Enter to dismiss") {
		t.Fatalf("remote window failure hidden: opens=%+v err=%v", mx.opens, err)
	}
}

func TestSSHPeerPolicyInteractiveCommands(t *testing.T) {
	posixHost := config.Host{Name: "devbox", Transport: "ssh devbox", Shell: "posix"}
	envSSHHost := config.Host{Name: "envbox", Transport: "env FOO=1 ssh envbox", Shell: "posix"}
	pwshHost := config.Host{Name: "winbox", Transport: "ssh winbox", Shell: "pwsh"}
	rawHost := config.Host{Name: "pod", Transport: "kubectl exec -it pod --", RawArgv: true}
	customHost := config.Host{Name: "bridge", Transport: "bridge box", Shell: "posix"}

	hasArgPrefix := func(t *testing.T, cmd, prefix string) bool {
		t.Helper()
		argv, ok := shell.FinalRawCommand(cmd)
		if !ok || len(argv) == 0 {
			t.Fatalf("failed to parse rendered command %q", cmd)
		}
		for _, a := range argv {
			if strings.HasPrefix(a, prefix) {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		name       string
		host       config.Host
		wantMarker string
		wantNew    string
		wantMarked bool
	}{
		{"posix ssh", posixHost, "env AX_ORIGIN_CLIENT=ssh:peer ", "env AX_ORIGIN_CLIENT=ssh:", true},
		{"env wrapped ssh", envSSHHost, "env AX_ORIGIN_CLIENT=ssh:peer ", "env AX_ORIGIN_CLIENT=ssh:", true},
		{"pwsh ssh", pwshHost, "$env:AX_ORIGIN_CLIENT='ssh:peer'; ", "$env:AX_ORIGIN_CLIENT='ssh:", true},
		{"raw_argv", rawHost, "AX_ORIGIN_CLIENT", "AX_ORIGIN_CLIENT", false},
		{"custom non-ssh", customHost, "AX_ORIGIN_CLIENT", "AX_ORIGIN_CLIENT", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, build := range []struct {
				label string
				fn    func(config.Host, ...string) (string, error)
			}{
				{"remoteInteractiveCommand", remoteInteractiveCommand},
				{"remoteInteractiveCommandResolved", remoteInteractiveCommandResolved},
			} {
				first, err := build.fn(tc.host, "attach", "rem-1", "--args", "")
				if err != nil {
					t.Fatalf("%s attach: %v", build.label, err)
				}
				second, err := build.fn(tc.host, "attach", "rem-1", "--args", "")
				if err != nil {
					t.Fatalf("%s attach repeat: %v", build.label, err)
				}
				if first != second {
					t.Fatalf("%s attach marker changed across invocations:\n1: %s\n2: %s", build.label, first, second)
				}
				if got := hasArgPrefix(t, first, tc.wantMarker); got != tc.wantMarked {
					t.Fatalf("%s attach = %q, hasArgPrefix(%q)=%v want %v", build.label, first, tc.wantMarker, got, tc.wantMarked)
				}

				newCmd, err := build.fn(tc.host, "new", "--with-args")
				if err != nil {
					t.Fatalf("%s new: %v", build.label, err)
				}
				if got := hasArgPrefix(t, newCmd, tc.wantNew); got != tc.wantMarked {
					t.Fatalf("%s new = %q, hasArgPrefix(%q)=%v want %v", build.label, newCmd, tc.wantNew, got, tc.wantMarked)
				}
			}

			empty := ""
			_, winCmd, _, err := sessionWindowCommand(config.Harness{}, tc.host, session.Session{
				Host:    tc.host.Name,
				Details: session.Details{ID: "rem-1"},
			}, &empty)
			if err != nil {
				t.Fatalf("sessionWindowCommand attach: %v", err)
			}
			if got := hasArgPrefix(t, winCmd, tc.wantMarker); got != tc.wantMarked {
				t.Fatalf("sessionWindowCommand attach = %q, hasArgPrefix(%q)=%v want %v", winCmd, tc.wantMarker, got, tc.wantMarked)
			}
		})
	}

	// Managed __ax_view commands keep their exact unmarked argv contract.
	runID := strings.Repeat("a", 32)
	_, viewCmd, _, err := sessionWindowCommand(config.Harness{}, posixHost, session.Session{
		Host:         posixHost.Name,
		Managed:      true,
		ManagedRunID: runID,
		Details:      session.Details{ID: "rem-1"},
	}, nil)
	if err != nil {
		t.Fatalf("sessionWindowCommand __ax_view: %v", err)
	}
	if strings.Contains(viewCmd, "AX_ORIGIN_CLIENT") {
		t.Fatalf("__ax_view unexpectedly marked: %q", viewCmd)
	}
}
