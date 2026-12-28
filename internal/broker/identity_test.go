//go:build darwin || linux

package broker

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
)

const (
	identityA = "a0000000-0000-4000-8000-000000000001"
	identityB = "b0000000-0000-4000-8000-000000000002"
)

func isolatedIdentity(t *testing.T, format string) Spec {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("AX_CONFIG", filepath.Join(home, "config.toml"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	for _, k := range []string{"CLAUDE_CONFIG_DIR", "GROK_HOME", "CODEX_HOME"} {
		t.Setenv(k, "")
	}
	return Spec{ID: identityA, Harness: format, Format: format, Dir: home, Argv: []string{format, "--session-id", identityB}}
}

func identityFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func checkIdentity(t *testing.T, spec Spec, pid int, want string, verified bool) {
	t.Helper()
	if got, ok := resolveIdentity(spec, pid); got != want || ok != verified {
		t.Fatalf("%s PID %d: got (%q, %t), want (%q, %t)", spec.Format, pid, got, ok, want, verified)
	}
}

func TestIdentityExtensionSwitchAndResume(t *testing.T) {
	for format, start := range map[string]func(string, int) error{"omp": live.StartOMP, "pi": live.StartPi} {
		t.Run(format, func(t *testing.T) {
			s := isolatedIdentity(t, format)
			pid, other := os.Getpid(), os.Getppid()
			path := axdir.StatePath(format+"-tui", strconv.Itoa(pid))
			checkIdentity(t, s, pid, "", false)
			identityFile(t, path, identityA+"\t"+identityB)
			checkIdentity(t, s, pid, identityA, false) // unbound heartbeat
			if err := start(identityA, pid); err != nil {
				t.Fatal(err)
			}
			checkIdentity(t, s, pid, "", false) // old PID report discarded
			identityFile(t, path, identityA+"\t"+identityA)
			checkIdentity(t, s, pid, identityA, true)
			for _, report := range []string{identityA + "\t", identityB + "\t" + identityB, identityA + "\thost/" + identityB, identityA + "\t" + identityB + "x"} {
				identityFile(t, path, report)
				checkIdentity(t, s, pid, identityA, false)
			}
			identityFile(t, path, identityA+"\t"+identityB)
			checkIdentity(t, s, pid, identityB, true)
			if live.LaunchPendingOrRunning(identityA) || live.LiveIDs()[identityA] {
				t.Fatal("launch ID remained a direct owner after /new")
			}
			if format == "pi" && (!live.PiSessionOpen(identityB) || live.PiSessionOpen(identityA)) {
				t.Fatal("backup veto did not follow the active Pi conversation")
			}
			if err := start(identityA, other); err != nil {
				t.Fatal(err)
			}
			sibling := axdir.StatePath(format+"-tui", strconv.Itoa(other))
			identityFile(t, sibling, identityA+"\t"+identityA)
			checkIdentity(t, s, other, identityA, true)
			checkIdentity(t, s, pid, identityB, true)
			identityFile(t, sibling, identityA+"\t"+identityB)
			checkIdentity(t, s, pid, identityA, false)
			identityFile(t, sibling, identityA+"\t"+identityA)
			old := time.Now().Add(-time.Minute)
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
			checkIdentity(t, s, pid, identityA, false)
			identityFile(t, path, identityA+"\t"+identityB)
			identityFile(t, path+".owner", identityA+"\tdirect:reused")
			checkIdentity(t, s, pid, identityA, false)
		})
	}
}

func TestIdentityOpenCodeHomeAndSwitch(t *testing.T) {
	s := isolatedIdentity(t, "opencode")
	pid := os.Getpid()
	path := axdir.StatePath("opencode-tui", strconv.Itoa(pid))
	// A user plugin list can prevent the inline probe from loading. Neither
	// a plausible resume command nor rendered text is a native report.
	s.ID = "ses_first"
	s.Argv = []string{"opencode", "--session", s.ID}
	s.Screen = func() string { return "OpenCode | ses_first" }
	checkIdentity(t, s, pid, "", false)
	s.ID = identityA
	identityFile(t, path, "")
	checkIdentity(t, s, pid, "", false) // a new TUI starts at home
	s.ID = "ses_first"
	checkIdentity(t, s, pid, s.ID, false)
	for _, id := range []string{s.ID, "ses_second"} {
		identityFile(t, path, id)
		checkIdentity(t, s, pid, id, true)
	}
	for _, id := range []string{"", "host/ses_other", identityA} {
		identityFile(t, path, id)
		checkIdentity(t, s, pid, s.ID, false)
	}
}

func TestIdentityNativeRegistries(t *testing.T) {
	pid := os.Getpid()
	birth := live.ProcessStartedAt(pid)
	t.Run("claude", func(t *testing.T) {
		s := isolatedIdentity(t, "claude")
		checkIdentity(t, s, pid, "", false)
		root := filepath.Join(s.Dir, ".claude")
		file := filepath.Join("sessions", strconv.Itoa(pid)+".json")
		entry := func(id string, start int64) string {
			return fmt.Sprintf(`{"pid":%d,"sessionId":%q,"startedAt":%d}`, pid, id, start)
		}
		identityFile(t, filepath.Join(root, file), entry(identityA, birth.UnixMilli()-1))
		checkIdentity(t, s, pid, s.ID, false)
		identityFile(t, filepath.Join(root, file), entry(identityB, birth.UnixMilli()))
		checkIdentity(t, s, pid, identityB, true)
		other := filepath.Join(s.Dir, "account")
		t.Setenv("CLAUDE_CONFIG_DIR", other)
		identityFile(t, filepath.Join(other, file), entry(identityA, birth.UnixMilli()))
		checkIdentity(t, s, pid, s.ID, false)
		s.Env = []string{"CLAUDE_CONFIG_DIR=" + root}
		checkIdentity(t, s, pid, identityB, true)
	})
	t.Run("grok", func(t *testing.T) {
		s := isolatedIdentity(t, "grok")
		checkIdentity(t, s, pid, "", false)
		file := filepath.Join(s.Dir, ".grok", "active_sessions.json")
		entry := func(id string, start int64) string {
			return fmt.Sprintf(`{"pid":%d,"session_id":%q,"pid_start":%d}`, pid, id, start)
		}
		active := entry(identityB, birth.UnixMicro())
		identityFile(t, file, "["+active+"]")
		checkIdentity(t, s, pid, identityB, true)
		for _, rows := range []string{entry(identityA, birth.UnixMicro()-1), active + "," + entry(identityA, birth.UnixMicro()), "corrupt"} {
			identityFile(t, file, "["+rows+"]")
			checkIdentity(t, s, pid, s.ID, false)
		}
	})
}

func TestIdentityExternalManagedRun(t *testing.T) {
	s := isolate(t)
	s.Harness, s.Format = "custom", "adapter:custom"
	s.Argv = []string{"/bin/sh", "-c", `printf '%s\n' "$1"; read -r line`, "custom", identityB}
	info := start(t, s)
	c := open(t, info)
	until(t, c, identityB)
	s.Screen = func() string { return identityB }
	checkIdentity(t, s, info.PID, s.ID, true)
	if _, ok := Lookup(identityB); ok {
		t.Fatal("a displayed native UUID became an external command's route")
	}
}

func TestIdentityCustomUsesSupervisedKeyOnly(t *testing.T) {
	s := isolatedIdentity(t, "adapter:fixture")
	s.ID = "custom-local-key"
	checkIdentity(t, s, os.Getpid(), s.ID, true)
	checkIdentity(t, s, 0, s.ID, false)
	s.ID = "foreign/session"
	checkIdentity(t, s, os.Getpid(), s.ID, false)
}
