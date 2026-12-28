package mux

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestTmuxVersionedOMPForeground(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	names := map[string]bool{"omp": true}
	old := processArgvFn
	t.Cleanup(func() { processArgvFn = old })
	processArgvFn = func(pid int) []string { return []string{"omp", "--session-id", "stale"} }
	p := Pane{Cmd: "19.8.6", Tag: "stale", SessionID: "stale"}
	spec, inspect, _ := prepareTmuxForegroundWithSpecForConfig(&p, names, cfg.Harnesses, nil)
	if !inspect || p.SessionID != "" {
		t.Fatal("did not inspect versioned executable independently of Claude")
	}
	applyTmuxForegroundListingDetailWithSpecForConfig(&p, "123 123 123 19.8.6", names, cfg.Harnesses, spec)
	if p.PID != 123 || p.Agent != "omp" || p.SessionID != "" || p.SessionVerified || !PaneCmdMayOwnHarnessForConfig(p, "omp", names, cfg.Harnesses) {
		t.Fatalf("expected foreground omp, not an assumed Session: %+v", p)
	}
	if PaneCmdMayOwnHarnessForConfig(p, "claude", cfg.HarnessNames(), cfg.Harnesses) {
		t.Fatal("versioned omp mistaken for Claude")
	}
	processArgvFn = func(int) []string { return []string{"other"} }
	p = Pane{Cmd: "19.8.6", Tag: "stale"}
	applyTmuxForegroundListingDetailWithSpecForConfig(&p, "123 123 123 omp", names, cfg.Harnesses, spec)
	if p.Agent != "" || p.SessionID != "" {
		t.Fatalf("version or flattened args alone identified omp: %+v", p)
	}
}

func TestCommandSessionIdentity(t *testing.T) {
	const id = "abc-123"
	cases := []struct {
		name  string
		start string
		want  bool
	}{
		{"runs it", "sh -c 'claude --session-id " + id + "'", true},
		{"parent ref only", "AX_PARENT='" + id + "' sh -c claude --session-id newid", false},
		{"run ref only", "AX_RUN='" + id + "' sh -c claude --session-id newid", false},
		{"deprecated group ref only", "AX_GROUP='" + id + "' sh -c claude --session-id newid", false},
		{"run and group refs, then runs it", "AX_RUN='" + id + "' AX_GROUP='" + id + "' sh -c 'claude --session-id " + id + "'", true},
		{"longer ID", "claude --resume " + id + "-other", false},
		{"quoted prompt", "claude --resume other 'inspect " + id + "'", false},
		{"prompt contains command", "claude 'codex resume " + id + "'", false},
		{"double quoted parent", "AX_PARENT=\"" + id + "\" claude --resume other", false},
		{"unrelated executable", "printf --resume " + id, false},
	}
	for _, c := range cases {
		if got := (sessionIDFromCmd(c.start, config.Default().HarnessNames()) == id); got != c.want {
			t.Errorf("%s: startCmdOwns(%q, %q) = %v, want %v", c.name, c.start, id, got, c.want)
		}
	}
}

func TestAntigravityPaneSessionID(t *testing.T) {
	for _, flag := range []string{"--conversation", "--resume", "-r"} {
		p := Pane{Cmd: "agy", Start: "agy " + flag + " '11111111-2222-4333-8444-555555555555'"}
		if got := paneSessionID(p, config.Default().HarnessNames(), true); got != "11111111-2222-4333-8444-555555555555" {
			t.Fatalf("%s: session ID = %q", flag, got)
		}
	}
}

func TestCommandSessionPathsAndAmbiguity(t *testing.T) {
	const id = "11111111-2222-4333-8444-555555555555"
	names := config.Default().HarnessNames()
	names["custom harness"] = true
	for command, want := range map[string]string{
		"claude --resume '/project with spaces/" + id + ".jsonl'": id,
		"pi --session '/sessions/2026-12-09_" + id + ".jsonl'":    id,
		"codex resume '" + id + "'":                               id,
		"agy --conversation=" + id:                                id,
		"'/bin/custom harness' --session-id '" + id + "'":         id,
		"claude --resume one; codex resume two":                   "",
		"claude --resume '$SESSION'":                              "$SESSION",
		"claude --resume \"$SESSION\"":                            "",
		"claude --resume $(printf " + id + ")":                    "",
		"claude -- 'codex resume " + id + "'":                     "",
		"claude --resume":                                         "",
		"sh -c claude --resume " + id:                             "",
	} {
		if got := sessionIDFromCmd(command, names); got != want {
			t.Errorf("%q: got %q, want %q", command, got, want)
		}
	}
}

func TestStaleTaggedPane(t *testing.T) {
	const id = "abc-123"
	cases := []struct {
		name  string
		cmd   string
		start string
		want  bool
	}{
		{"shell prompt with no owner", "zsh", "", true},
		{"shell prompt with parent env only", "bash", "AX_PARENT='" + id + "' sh -c claude --session-id child", true},
		{"shell wrapper still owns session", "sh", "sh -c 'claude --session-id " + id + "'", false},
		{"attach client still running", "ax", "", false},
		{"harness still running", "claude", "", false},
	}
	for _, c := range cases {
		if got := (paneSessionID(Pane{Cmd: c.cmd, Start: c.start, Tag: id}, config.Default().HarnessNames(), true) == ""); got != c.want {
			t.Errorf("%s: staleTaggedPane(%q, %q, %q) = %v, want %v", c.name, c.cmd, c.start, id, got, c.want)
		}
	}
}

func TestNewUsesSelectedBackend(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte(`mux = "none"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", path)

	if _, ok := New("zellij").(zellij); !ok {
		t.Fatalf("New(zellij) = %T, want zellij", New("zellij"))
	}
}

func clearMuxHost(t *testing.T) {
	t.Helper()
	t.Setenv("TERN_CONFIG_DIR", t.TempDir())
	t.Setenv("TERN_EXE", "")
	for _, key := range []string{"TMUX", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID", "TERM_PROGRAM", "TERN_PANE", "TERN_PANE_SOCKET", "TERN_DAEMON_SOCKET", "TERN_WINDOW_KEY", "REX_BLOCK", "REX_SERVER", "AX_REX_ORIGIN"} {
		t.Setenv(key, "")
	}
}

func TestEffectiveNameReportsPlatformDefault(t *testing.T) {
	clearMuxHost(t)
	cases := []struct {
		name string
		goos string
		want string
	}{
		{"", "darwin", "tmux"},
		{"unknown", "linux", "tmux"},
		{"", "windows", "none"},
		{"unknown", "windows", "none"},
		{"tmux", "windows", "tmux"},
		{"zellij", "windows", "zellij"},
		{"process", "darwin", "none"},
		{"none", "windows", "none"},
	}
	for _, tc := range cases {
		if got := effectiveName(tc.name, tc.goos); got != tc.want {
			t.Errorf("effectiveName(%q, %q) = %q, want %q", tc.name, tc.goos, got, tc.want)
		}
	}
}

func TestDetectedNameFollowsHost(t *testing.T) {
	clearMuxHost(t)
	if got := DetectedName(); got != "" {
		t.Fatalf("standalone host = %q", got)
	}
	t.Setenv("TMUX", "outer")
	t.Setenv("HERDR_SOCKET_PATH", "socket")
	if got := detectedName("linux"); got != "tmux" {
		t.Fatalf("tmux host = %q", got)
	}
	t.Setenv("ZELLIJ", "1")
	if got := DetectedName(); got != "zellij" {
		t.Fatalf("Zellij host = %q", got)
	}
	t.Setenv("HERDR_ACTIVE_PANE_ID", "w1:p1")
	if runtime.GOOS != "windows" && DetectedName() != "herdr" {
		t.Fatal("Herdr popup did not override inherited mux environment")
	}
}

func TestRexDetectionNeedsNativeBlockAndNeverBootstrapsTmux(t *testing.T) {
	clearMuxHost(t)
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:label")
	if detectedName("darwin") != "" {
		t.Fatal("accepted a label as the native caller")
	}
	t.Setenv("REX_BLOCK", "block:12345678-1234-4321-9876-000000000001")
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(t.TempDir(), "missing.sock"))
	if detectedName("darwin") != "rex" || effectiveName("tmux", "darwin") != "tmux" {
		t.Fatal("caller detection or explicit override failed")
	}
	cfg := config.Config{Mux: "rex"}
	m := EnsureForLaunch(NewForConfig(cfg), cfg)
	if m.Active() || BackendName(m, cfg) != "rex" {
		t.Fatal("inactive Rex fell back to another mux")
	}
}

func TestZellijAutoDetectionAndExplicitOverrides(t *testing.T) {
	clearMuxHost(t)
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SESSION_NAME", "workspace")
	t.Setenv("ZELLIJ_PANE_ID", "7")
	t.Setenv("TMUX_PANE", "%2")
	if _, ok := New("").(zellij); !ok || EffectiveName("") != "zellij" || CurrentPane("") != "workspace/terminal_7" {
		t.Fatal("active Zellij was not selected")
	}
	if _, ok := New("tmux").(tmux); !ok || CurrentPane("tmux") != "%2" {
		t.Fatal("explicit tmux override was ignored")
	}
	if _, ok := New("none").(none); !ok {
		t.Fatal("explicit no-multiplexer mode was ignored")
	}
}

func TestPrefixName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	t.Setenv("AX_CONFIG", path)

	if got := prefixName("proj·claude"); got != "ax:proj·claude" {
		t.Errorf("prefixName = %q, want ax:proj·claude", got)
	}
	if got := prefixName(""); got != "" {
		t.Errorf("prefixName(\"\") = %q, want empty", got)
	}
	if got := prefixName("ax:proj·claude"); got != "ax:proj·claude" {
		t.Errorf("prefixName must not stack: got %q", got)
	}

	if err := os.WriteFile(path, []byte(`mux_prefix = "off"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := prefixName("proj·claude"); got != "proj·claude" {
		t.Errorf("prefixName with mux_prefix=off = %q, want unprefixed", got)
	}

	if err := os.WriteFile(path, []byte(`mux_prefix = "team:"`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := prefixName("proj·claude"); got != "team:proj·claude" {
		t.Errorf("prefixName with custom mux_prefix = %q, want team:proj·claude", got)
	}
}

func TestWindowArgs(t *testing.T) {
	got := windowArgs("/proj", "ax:proj·claude", "claude --resume x", "", true)
	want := []string{"new-window", "-P", "-F", "#{pane_id}", "-n", "ax:proj·claude", "-c", "/proj", "/bin/sh", "-c", "claude --resume x"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("windowArgs = %v, want %v", got, want)
	}
	got = windowArgs("", "ax:proj·claude", "claude", "", false)
	want = []string{"new-window", "-P", "-F", "#{pane_id}", "-d", "-n", "ax:proj·claude", "/bin/sh", "-c", "claude"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("windowArgs (background, no dir) = %v, want %v", got, want)
	}

	got = windowArgs("/proj", "ax:proj·claude", "claude", "ax:proj", true)
	want = []string{"new-window", "-P", "-F", "#{pane_id}", "-n", "ax:proj·claude", "-c", "/proj", "-t", "ax_proj:", "/bin/sh", "-c", "claude"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("windowArgs (grouped) = %v, want %v", got, want)
	}
}

func TestTmuxGeneratedNames(t *testing.T) {
	installFakeTmux(t)
	for _, tc := range []struct{ prefix, session, window string }{
		{"", "ax-infra", "deploy-config"},
		{"off", "infra", "deploy-config"},
		{"team:", "team_infra", "team:deploy-config"},
		{"[ax] ", "[ax] infra", "[ax] deploy-config"},
	} {
		t.Run(tc.session, func(t *testing.T) {
			cfg := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(cfg, []byte("mux_prefix = '"+tc.prefix+"'\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", cfg)
			log := filepath.Join(t.TempDir(), "tmux.log")
			t.Setenv("TMUX_FAKE_LOG", log)
			if err := (tmux{}).Open("", "deploy-config", "cat", "", "infra", false); err != nil {
				t.Fatal(err)
			}
			calls := readFile(t, log)
			if !strings.Contains(calls, "new-session -d -s "+tc.session+" -P") ||
				!strings.Contains(calls, "-n "+tc.window+" -t "+tc.session+":") {
				t.Fatalf("unexpected generated session or window name: %s", calls)
			}
		})
	}
}

func TestTmuxOpenRejectsEmptyCommand(t *testing.T) {
	err := (tmux{}).Open("", "title", " \t", "sid", "", true)
	if err == nil || !strings.Contains(err.Error(), "empty tmux command") {
		t.Fatalf("tmux.Open empty command = %v, want refusal", err)
	}
}

func TestTmuxGroupedEnsureSessionIncludesStderr(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX_FAKE_FAIL_NEW_SESSION", "1")

	err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", true)
	if err == nil {
		t.Fatal("tmux.Open grouped with failing new-session = nil, want error")
	}
	if msg := err.Error(); !strings.Contains(msg, "tmux new-session") || !strings.Contains(msg, "new-session stderr detail") {
		t.Fatalf("tmux.Open grouped new-session error = %q, want stderr detail", msg)
	}
}

func TestTmuxGroupedFocusFailureIncludesStderr(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX_FAKE_HAS_SESSION", "1")
	t.Setenv("TMUX_FAKE_FAIL_SWITCH", "1")

	err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", true)
	if err == nil {
		t.Fatal("tmux.Open grouped with failing switch-client = nil, want error")
	}
	if msg := err.Error(); !strings.Contains(msg, "tmux switch-client") || !strings.Contains(msg, "switch-client stderr detail") {
		t.Fatalf("tmux.Open grouped switch-client error = %q, want stderr detail", msg)
	}
}

func TestTmuxGroupedFocusSwitchesToNewWindow(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX_FAKE_HAS_SESSION", "1")
	log := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", log)

	err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", true)
	if err != nil {
		t.Fatalf("tmux.Open grouped focus = %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(data)
	if !strings.Contains(calls, "switch-client -t @123\n") {
		t.Fatalf("tmux calls = %q, want switch-client to target new window @123", calls)
	}
	if strings.Contains(calls, "switch-client -t ax-group\n") {
		t.Fatalf("tmux calls = %q, must not switch only to the target session", calls)
	}
}

func TestTmuxGroupedFocusPinsCurrentPaneClient(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX", "/tmp/tmux-test,1,0") // portable-ok: fake tmux client environment
	t.Setenv("TMUX_PANE", "%42")
	t.Setenv("TMUX_FAKE_FAIL_DISPLAY", "1")
	t.Setenv("TMUX_FAKE_HAS_SESSION", "1")
	t.Setenv("TMUX_FAKE_CLIENTS", "/dev/pts/7\t%42\n/dev/pts/8\t%99\n")
	log := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", log)

	err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", true)
	if err != nil {
		t.Fatalf("tmux.Open grouped focus = %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(data)
	if !strings.Contains(calls, "switch-client -c /dev/pts/7 -t @123\n") {
		t.Fatalf("tmux calls = %q, want switch-client pinned to /dev/pts/7", calls)
	}
}

func TestTmuxGroupedFocusPinsDisplayMessageClientWithSamePaneClients(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX", "/tmp/tmux-test,1,0") // portable-ok: fake tmux client environment
	t.Setenv("TMUX_PANE", "%42")
	t.Setenv("TMUX_FAKE_HAS_SESSION", "1")
	t.Setenv("TMUX_FAKE_CURRENT_CLIENT", "/dev/pts/8")
	t.Setenv("TMUX_FAKE_CLIENTS", "/dev/pts/7\t%42\n/dev/pts/8\t%42\n")
	log := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", log)

	err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", true)
	if err != nil {
		t.Fatalf("tmux.Open grouped focus = %v", err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(data)
	if !strings.Contains(calls, "display-message -p #{client_name}\n") {
		t.Fatalf("tmux calls = %q, want display-message current-client probe", calls)
	}
	if !strings.Contains(calls, "switch-client -c /dev/pts/8 -t @123\n") {
		t.Fatalf("tmux calls = %q, want switch-client pinned to display-message client /dev/pts/8", calls)
	}
	if strings.Contains(calls, "switch-client -c /dev/pts/7 -t @123\n") {
		t.Fatalf("tmux calls = %q, must not choose the first same-pane client", calls)
	}
}

func TestTmuxGroupedNewSessionKillsStrayWindow(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))

	log := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", log)

	if err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", false); err != nil {
		t.Fatalf("tmux.Open grouped = %v", err)
	}
	calls := readFile(t, log)
	if !strings.Contains(calls, "new-session -d -s ax-group -P -F #{window_id}\n") {
		t.Fatalf("tmux calls = %q, want new-session to print the initial window id", calls)
	}
	if !strings.Contains(calls, "kill-window -t @88\n") {
		t.Fatalf("tmux calls = %q, want the stray initial window @88 killed", calls)
	}

	if strings.Index(calls, "new-window") > strings.Index(calls, "kill-window -t @88") {
		t.Fatalf("tmux calls = %q, kill-window must come after new-window", calls)
	}
}

func TestTmuxGroupedFailureKillsOwnedInitialWindow(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	log := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", log)
	t.Setenv("TMUX_FAKE_FAIL_NEW_WINDOW", "1")
	if err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", false); err == nil {
		t.Fatal("new-window failure was ignored")
	}
	calls := readFile(t, log)
	if !strings.Contains(calls, "kill-window -t @88\n") {
		t.Fatalf("owned initial window was left behind: %s", calls)
	}
	t.Setenv("TMUX_FAKE_FAIL_NEW_WINDOW", "")
	t.Setenv("TMUX_FAKE_HAS_SESSION", "1")
	t.Setenv("TMUX_FAKE_FAIL_MOVE", "1")
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tfixture\t@5\tfixture\t0\t0\t@5\tsid\tclaude\t/project\t100\t0\t/dev/tty-test\tclaude --resume sid\n")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (tmux{}).MoveWindow("sid", "group"); err == nil {
		t.Fatal("move-window failure was ignored")
	}
	calls = readFile(t, log)
	if !strings.Contains(calls, "move-window") || strings.Contains(calls, "kill-window") || strings.Contains(calls, "new-session") {
		t.Fatalf("existing session was cleaned up: %s", calls)
	}
	t.Setenv("TMUX_FAKE_HAS_SESSION", "")
	if err := (tmux{}).MoveWindow("sid", "group"); err == nil {
		t.Fatal("expected move failure")
	}
	if calls = readFile(t, log); strings.Count(calls, "kill-window -t @88") != 1 || strings.Count(calls, "move-window") != 2 {
		t.Fatal(calls)
	}
}

func TestTmuxGroupedExistingSessionNoStrayKill(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX_FAKE_HAS_SESSION", "1")
	log := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", log)

	if err := (tmux{}).Open("", "title", "claude --resume x", "sid", "group", false); err != nil {
		t.Fatalf("tmux.Open grouped = %v", err)
	}
	calls := readFile(t, log)
	if strings.Contains(calls, "new-session") {
		t.Fatalf("tmux calls = %q, existing session must not be recreated", calls)
	}
	if strings.Contains(calls, "kill-window") {
		t.Fatalf("tmux calls = %q, must not kill any window when no session was created", calls)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func installFakeTmux(t *testing.T) {
	t.Helper()
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	if runtime.GOOS == "windows" {
		t.Skip("fake tmux helper uses a POSIX shell script")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "tmux")
	script := `#!/bin/sh
if [ "$1" = -u ]; then shift; fi
if [ -n "$TMUX_FAKE_LOG" ]; then
	printf '%s\n' "$*" >> "$TMUX_FAKE_LOG"
fi
case "$1" in
has-session)
	if [ "$TMUX_FAKE_HAS_SESSION" = "1" ]; then
		exit 0
	fi
	exit 1
	;;
new-session)
	if [ "$TMUX_FAKE_FAIL_NEW_SESSION" = "1" ]; then
		echo "new-session stderr detail" >&2
		exit 42
	fi
	echo "@88"
	exit 0
	;;
kill-window)
	exit 0
	;;
new-window)
	if [ "$TMUX_FAKE_FAIL_NEW_WINDOW" = "1" ]; then
		echo "new-window failed" >&2
		exit 45
	fi
	echo "@123"
	exit 0
	;;
move-window)
	if [ "$TMUX_FAKE_FAIL_MOVE" = "1" ]; then
		echo "move-window failed" >&2
		exit 46
	fi
	exit 0
	;;
list-clients)
	if [ -n "$TMUX_FAKE_CLIENTS" ]; then
		printf '%b' "$TMUX_FAKE_CLIENTS"
	fi
	exit 0
	;;
list-windows)
	printf '%b' "$TMUX_FAKE_WINDOWS"
	exit 0
	;;
list-panes)
	if [ -n "$TMUX_FAKE_PANES" ]; then
		printf '%b' "$TMUX_FAKE_PANES"
	fi
	exit 0
	;;
display-message)
	if [ "$TMUX_FAKE_FAIL_DISPLAY" = "1" ]; then
		exit 44
	fi
	if [ -n "$TMUX_FAKE_CURRENT_CLIENT" ]; then
		printf '%s\n' "$TMUX_FAKE_CURRENT_CLIENT"
	fi
	exit 0
	;;
set-option)
	exit 0
	;;
switch-client)
	if [ "$TMUX_FAKE_FAIL_SWITCH" = "1" ]; then
		echo "switch-client stderr detail" >&2
		exit 43
	fi
	exit 0
	;;
*)
	exit 0
	;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestTmuxSendRefusesShellForegroundPane(t *testing.T) {
	installFakeTmux(t)
	id := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tfixture\t@5\tfixture\t0\t0\t@5\t"+id+"\tbash\t/project\t100\t0\t/dev/tty-test\tax attach "+id+"\n")

	err := (tmux{}).Send(id, "ADDENDUM — local development notes", true)
	if err == nil || !strings.Contains(err.Error(), "shell") {
		t.Fatalf("tmux.Send into a shell pane = %v, want a refusal naming the shell", err)
	}
}

// Give the fixture an exact foreground argv independent of its tmux tag.
func installCodexForeground(t *testing.T, id string) {
	t.Helper()
	dir := t.TempDir()
	session := filepath.Join(dir, "session")
	if err := os.WriteFile(session, []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\necho '100 100 100 codex'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_CODEX_SESSION", session)
	old := processArgvFn
	t.Cleanup(func() { processArgvFn = old })
	processArgvFn = func(pid int) []string {
		if pid != 100 {
			return nil
		}
		return []string{"codex", "resume", readFile(t, session)}
	}
}

func TestTmuxSendUsesBracketedPasteForSingleLinePrompts(t *testing.T) {
	installFakeTmux(t)
	logPath := filepath.Join(t.TempDir(), "tmux.log")
	t.Setenv("TMUX_FAKE_LOG", logPath)
	id := "019ff8ea-876e-7941-8aa3-1316b0cd0018"
	installCodexForeground(t, id)
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tcodex\t%96\tRoomba\t2\t1\t@9\t"+id+"\tcodex\t/project\t100\t0\t/dev/tty-test\tcodex\n")

	if err := (tmux{}).Send(id, "single line prompt without newline", true); err != nil {
		t.Fatalf("tmux.Send prompt: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logged := string(raw)
	if !strings.Contains(logged, "paste-buffer -d -p -b ") || !strings.Contains(logged, "send-keys -t %96 Enter") {
		t.Fatalf("expected bracketed paste-buffer -p + Enter for single-line prompt, got:\n%s", logged)
	}
	if strings.Contains(logged, "send-keys -t %96 -l") {
		t.Fatalf("expected single-line prompt not to burst via send-keys -l, got:\n%s", logged)
	}

	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (tmux{}).Send(id, "y", true); err != nil {
		t.Fatalf("tmux.Send single char: %v", err)
	}
	raw2, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logged2 := string(raw2)
	if !strings.Contains(logged2, "send-keys -t %96 -l -- y") || !strings.Contains(logged2, "send-keys -t %96 Enter") {
		t.Fatalf("expected single-char confirmation to use send-keys -l + Enter, got:\n%s", logged2)
	}
}

func TestLocatePaneFallbackSkipsShellPane(t *testing.T) {
	installFakeTmux(t)
	id := "019ff8ea-876e-7941-8aa3-1316b0cd0017"

	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tfixture\t@5\tfixture\t0\t0\t@5\t\tzsh\t/project\t100\t0\t/dev/tty-test\tclaude --resume "+id+"\n")

	if w, ok := SessionPane((tmux{}).Panes(), id); ok {
		t.Fatalf("lookup matched shell pane %q, want no input target", w.Target())
	}

	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tfixture\t@5\tfixture\t0\t0\t@5\t\tclaude\t/project\t100\t0\t/dev/tty-test\tclaude --resume "+id+"\n")
	w, ok := SessionPane((tmux{}).Panes(), id)
	if !ok || w.Target() != "@5" || w.Cmd != "claude" {
		t.Fatalf("locatePane harness pane = (%q, %q, %v), want (@5, claude, true)", w.Target(), w.Cmd, ok)
	}
}

func TestLocateStillFindsShellPaneWindow(t *testing.T) {
	installFakeTmux(t)
	id := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tfixture\t@5\tfixture\t0\t0\t@5\t"+id+"\tbash\t/project\t100\t0\t/dev/tty-test\tax attach "+id+"\n")

	if w, ok := SessionPane((tmux{}).Panes(), id); !ok || w.Target() != "@5" {
		t.Fatalf("tagged shell pane = (%q, %v), want (@5, true)", w.Target(), ok)
	}
}

func TestNoneSendAndInterruptFail(t *testing.T) {
	if err := (none{}).Send("id", "text", true); err == nil {
		t.Error("none.Send = nil, want an error (input cannot be delivered)")
	}
	if err := (none{}).Interrupt("id"); err == nil {
		t.Error("none.Interrupt = nil, want an error")
	}
}

func TestCloseWindowArgs(t *testing.T) {
	got := closeWindowArgs("@7")
	want := []string{"kill-window", "-t", "@7"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("closeWindowArgs = %v, want %v", got, want)
	}
}

func TestNoneRejectsWindowOperations(t *testing.T) {
	for name, err := range map[string]error{
		"close":       (none{}).CloseWindow("id"),
		"move":        (none{}).MoveWindow("id", "target"),
		"focus":       (none{}).Focus("id"),
		"open":        (none{}).Open("/proj", "title", "cmd", "id", "", true),
		"open target": (none{}).Open("/proj", "title", "cmd", "id", "ax:proj", true),
	} {
		if err == nil || !strings.Contains(err.Error(), "no active Client") {
			t.Errorf("%s reported success without a multiplexer: %v", name, err)
		}
	}
}

func TestTmuxSessionName(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"ax:agentswitch", "ax_agentswitch"},
		{"ax.foo", "ax_foo"},
		{"ax:foo.bar", "ax_foo_bar"},
		{"ax:proj·claude", "ax_proj·claude"},
		{"normal", "normal"},
		{"with space", "with space"},
	}
	for _, c := range cases {
		if got := tmuxSessionName(c.in); got != c.want {
			t.Errorf("tmuxSessionName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSessionPaneIDFallbackRejectsStaleShellTag(t *testing.T) {
	panes := []Pane{
		{ID: "%1", Cmd: "zsh", Tag: "stale-sid", Locator: "main:1.0"},
		{ID: "%2", Cmd: "agy", Locator: "main:2.0"},
		{ID: "%3", Cmd: "claude", Tag: "fresh-tag", Locator: "main:3.0"},
	}
	if p, ok := SessionPane(panes, "stale-sid"); ok {
		t.Fatalf("stale interactive shell tag must not match: %+v", p)
	}
	if p, ok := SessionPane(panes, "%2"); !ok || p.ID != "%2" {
		t.Fatalf("explicit pane ID match failed: pane=%+v ok=%v", p, ok)
	}
	if p, ok := SessionPane(panes, "fresh-tag"); !ok || p.ID != "%3" {
		t.Fatalf("live non-shell tag fallback failed: pane=%+v ok=%v", p, ok)
	}
}

func TestTmuxInventorySkipsTaggedWebViewerSessionsOnly(t *testing.T) {
	installFakeTmux(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
	t.Setenv("TMUX_FAKE_PANES",
		"100:1\t$1\tReview\t%7\tmain\t2\t1\t@2\t"+id+"\tagy\t/project\t100\t0\t/dev/tty-test\tagy\t\n"+
			"100:1\t$8\tNotes\t%8\tax-web-notes\t1\t1\t@3\t\tbash\t/project\t101\t0\t/dev/tty-test\tbash\t\n"+
			"100:1\t$9\tReview\t%7\tax-web-809074fe\t2\t1\t@2\t"+id+"\tagy\t/project\t100\t0\t/dev/tty-test\tagy\t1\n")

	inv, err := (tmux{}).Inventory()
	if err != nil {
		t.Fatalf("Inventory error: %v", err)
	}
	if len(inv.Panes) != 2 {
		t.Fatalf("expected real main + untagged user ax-web-notes panes, got %+v", inv.Panes)
	}
	for _, rec := range inv.Windows {
		if rec.SessionID == "$9" {
			t.Fatalf("tagged @ax_viewer=1 viewer session leaked into Windows: %+v", rec)
		}
	}
}

func TestIsNoTmuxServerErrChecksExitErrorStderr(t *testing.T) {
	exitErr := &exec.ExitError{Stderr: []byte("no server running on /tmp/tmux-1000/default\n")}
	if !isNoTmuxServerErr(exitErr) {
		t.Fatal("expected ExitError with no-server stderr to match")
	}
	wrapped := fmt.Errorf("tmux list-panes: %w", exitErr)
	if !isNoTmuxServerErr(wrapped) {
		t.Fatal("expected wrapped ExitError with no-server stderr to match")
	}
	otherErr := &exec.ExitError{Stderr: []byte("can't find session: foo\n")}
	if isNoTmuxServerErr(otherErr) {
		t.Fatal("unrelated ExitError stderr must not match no-server")
	}
}

func TestTmuxSendAbortsWhenPaneRespawnsToShellMidSend(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake tmux")
	}
	for _, mutateOn := range []string{"set-buffer", "if-shell"} {
		t.Run(mutateOn, func(t *testing.T) {
			dir := t.TempDir()
			stateFile := filepath.Join(dir, "panes.txt")
			logFile := filepath.Join(dir, "tmux.log")
			id := "019ff8ea-876e-7941-8aa3-1316b0cd0099"
			installCodexForeground(t, id)
			initialPane := "100:1\t$0\tcodex\t%96\tRoomba\t2\t1\t@9\t" + id + "\tcodex\t/project\t100\t0\t/dev/tty-test\tcodex\n"
			shellPane := "100:1\t$0\tzsh\t%96\tRoomba\t2\t1\t@9\t\tzsh\t/project\t200\t0\t/dev/tty-test\t-zsh\n"
			if err := os.WriteFile(stateFile, []byte(initialPane), 0o600); err != nil {
				t.Fatal(err)
			}
			script := `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_LOG"
case "$1" in
-u) shift ;;
esac
cmd="$1"
case "$cmd" in
list-panes)
	cat "$FAKE_STATE"
	exit 0
	;;
set-buffer)
	if [ "$MUTATE_ON" = "set-buffer" ]; then
		printf '%s' "$SHELL_PANE" > "$FAKE_STATE"
	fi
	exit 0
	;;
if-shell)
	if [ "$MUTATE_ON" = "if-shell" ]; then
		printf '%s' "$SHELL_PANE" > "$FAKE_STATE"
	fi
	exit 0
	;;
*)
	exit 0
	;;
esac
`
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAKE_STATE", stateFile)
			t.Setenv("FAKE_LOG", logFile)
			t.Setenv("MUTATE_ON", mutateOn)
			t.Setenv("SHELL_PANE", shellPane)

			err := (tmux{}).Send(id, "prompt that must never hit shell", true)
			if err == nil {
				t.Fatalf("Send(%s) = nil, want abort error", mutateOn)
			}
			if errors.Is(err, ErrTextStaged) != (mutateOn == "if-shell") {
				t.Fatalf("staged outcome at %s: %v", mutateOn, err)
			}
			raw, readErr := os.ReadFile(logFile)
			if readErr != nil {
				t.Fatal(readErr)
			}
			logged := string(raw)
			if !strings.Contains(logged, "set-buffer") {
				t.Fatalf("never reached the foreground change:\n%s", logged)
			}
			if mutateOn == "set-buffer" && strings.Contains(logged, "paste-buffer") {
				t.Fatalf("paste-buffer ran after pane respawned to shell:\n%s", logged)
			}
			if strings.Contains(logged, "Enter") {
				t.Fatalf("Enter ran after pane respawned to shell:\n%s", logged)
			}
		})
	}
}

func TestTmuxSendVerifiedRejectsSessionSwitchAndGuardsPwsh(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake tmux")
	}
	cond := buildTmuxSendCond(Pane{rootPID: 100})
	for _, sh := range []string{"sh", "bash", "zsh", "fish", "pwsh", "powershell", "powershell.exe", "cmd", "cmd.exe", "nu", "xonsh"} {
		if !strings.Contains(cond, "#{!=:#{pane_current_command},"+sh+"}") {
			t.Fatalf("buildTmuxSendCond missing shell guard %q: %s", sh, cond)
		}
	}
	if strings.Count(cond, "{") != strings.Count(cond, "}") {
		t.Fatalf("unbalanced braces in buildTmuxSendCond: %s", cond)
	}

	dir := t.TempDir()
	stateFile := filepath.Join(dir, "panes.txt")
	logFile := filepath.Join(dir, "tmux.log")
	installCodexForeground(t, "sess-a")
	paneA := "100:1\t$0\tcodex\t%96\tRoomba\t2\t1\t@9\tsess-a\tcodex\t/project\t100\t0\t/dev/tty-test\tcodex\n"
	paneB := "100:1\t$0\tcodex\t%96\tRoomba\t2\t1\t@9\tsess-b\tcodex\t/project\t100\t0\t/dev/tty-test\tcodex\n"
	if err := os.WriteFile(stateFile, []byte(paneA), 0o600); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_LOG"
case "$1" in
-u) shift ;;
esac
case "$1" in
list-panes)
	cat "$FAKE_STATE"
	exit 0
	;;
set-buffer)
	printf '%s' "$PANE_B" > "$FAKE_STATE"
	printf '%s' sess-b > "$FAKE_CODEX_SESSION"
	exit 0
	;;
*)
	exit 0
	;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_STATE", stateFile)
	t.Setenv("FAKE_LOG", logFile)
	t.Setenv("PANE_B", paneB)

	if err := (tmux{}).SendVerified("%96", "sess-a", "do not deliver to sess-b", true); err == nil {
		t.Fatal("expected SendVerified to abort when pane switched from sess-a to sess-b with same PID")
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "set-buffer") || strings.Contains(string(raw), "paste-buffer") || strings.Contains(string(raw), "Enter") {
		t.Fatalf("unexpected delivery after session switch:\n%s", string(raw))
	}

	for _, sh := range []string{"ksh", "dash"} {
		if !strings.Contains(cond, "#{!=:#{pane_current_command},"+sh+"}") {
			t.Fatalf("buildTmuxSendCond missing %q: %s", sh, cond)
		}
	}
	if err := tmuxPaneMatchesExpected(Pane{Cmd: "vim"}, "sess-a", map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected untagged vim pane rejected by tmuxPaneMatchesExpected")
	}
	if err := tmuxPaneMatchesExpected(Pane{Cmd: "opencode", SessionID: "ses_next", Tag: "ses_orig"}, "ses_next", map[string]bool{"opencode": true}); err != nil {
		t.Fatalf("expected switched OpenCode route accepted when SessionID matches: %v", err)
	}
	if err := (tmux{}).InterruptVerified("%96", "sess-a"); err == nil {
		t.Fatal("expected InterruptVerified rejected when pane switched to sess-b")
	}

	if got := paneSessionID(Pane{Cmd: "vim", Tag: "sess-a", Start: "claude --resume sess-a"}, config.Default().HarnessNames(), true); got != "" {
		t.Fatalf("expected stale tag on vim to produce empty SessionID, got %q", got)
	}
	if err := tmuxPaneMatchesExpected(Pane{Cmd: "vim", Tag: "sess-a"}, "sess-a", config.Default().HarnessNames()); err == nil {
		t.Fatal("expected vim carrying stale tag rejected by tmuxPaneMatchesExpected")
	}
	if err := tmuxPaneMatchesExpected(Pane{Cmd: "codex"}, "sess-a", config.Default().HarnessNames()); err == nil {
		t.Fatal("expected bare codex with no Session identity rejected by tmuxPaneMatchesExpected")
	}
	boundCond := buildTmuxSendCond(Pane{
		rootPID:  100,
		Cmd:      "codex",
		Tag:      "sess-a",
		Location: Location{SessionID: "$1", WindowID: "@4"},
	})
	for _, want := range []string{
		"#{==:#{pane_current_command},codex}",
		"#{==:#{@ax_session},sess-a}",
		"#{==:#{session_id},$1}",
		"#{==:#{window_id},@4}",
	} {
		if !strings.Contains(boundCond, want) {
			t.Fatalf("buildTmuxSendCond missing %q: %s", want, boundCond)
		}
	}
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tvim\t%96\tRoomba\t2\t1\t@9\tsess-a\tvim\t/project\t100\t0\t/dev/tty-test\tclaude --resume sess-a\n")
	installFakeTmux(t)
	if err := (tmux{}).SendVerified("%96", "sess-a", "never paste into vim", true); err == nil {
		t.Fatal("expected SendVerified into stale-tagged vim to fail")
	}
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tcodex\t%96\tRoomba\t2\t1\t@9\t\tcodex\t/project\t100\t0\t/dev/tty-test\tcodex\n")
	if err := (tmux{}).SendVerified("%96", "sess-a", "never paste into bare codex", true); err == nil {
		t.Fatal("expected SendVerified into bare codex without session identity to fail")
	}

	spillStart := "/bin/sh /tmp/" + restoreWrapperMarker("sess-a") + "123.sh"
	if got := paneSessionID(Pane{Cmd: "vim", Tag: "sess-a", Start: spillStart}, config.Default().HarnessNames(), true); got != "" {
		t.Fatalf("expected restored spill pane running vim to produce empty SessionID, got %q", got)
	}
	t.Setenv("TMUX_FAKE_PANES", "100:1\t$0\tvim\t%96\tRoomba\t2\t1\t@9\tsess-a\tvim\t/project\t100\t0\t/dev/tty-test\t"+spillStart+"\n")
	if err := (tmux{}).SendVerified("%96", "sess-a", "never paste into restored vim", true); err == nil {
		t.Fatal("expected SendVerified into restored spill pane running vim to fail")
	}
	if got := paneSessionID(Pane{Cmd: "opencode", Tag: "ses_orig", PID: 0}, config.Default().HarnessNames(), true); got != "" {
		t.Fatalf("expected PID-less opencode launch title to produce empty SessionID, got %q", got)
	}
	bunOpenCode := Pane{Cmd: "bun", Start: "bun /fixture/bin/opencode", Tag: "ses_orig", PID: 0}
	if got := paneSessionID(bunOpenCode, config.Default().HarnessNames(), true); got != "" {
		t.Fatalf("expected PID-less interpreter-launched opencode to produce empty SessionID, got %q", got)
	}
	if !isOpenCodePane(bunOpenCode, config.Default().HarnessNames()) {
		t.Fatal("expected isOpenCodePane to recognize bun /fixture/bin/opencode")
	}
	ocHarnesses := []config.Harness{{Name: "oc", Format: "opencode", LaunchArgv: []string{"oc"}}}
	ocNames := map[string]bool{"oc": true}
	ocAliasPane := Pane{Cmd: "oc", Tag: "ses_alias", PID: 0}
	if got := paneSessionIDForConfig(ocAliasPane, ocNames, ocHarnesses, true); got != "" {
		t.Fatalf("expected PID-less custom OpenCode alias to produce empty SessionID, got %q", got)
	}
	if !isOpenCodePaneForConfig(ocAliasPane, ocNames, ocHarnesses) {
		t.Fatal("expected isOpenCodePaneForConfig to recognize custom Format=opencode alias")
	}
}
