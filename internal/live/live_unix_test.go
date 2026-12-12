//go:build unix

package live

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestPendingLaunchIsOnlyAVeto(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	// Same birth token, but the process doesn't hold the agy Session lock.
	if err := StartDirect("pending", os.Getpid(), "agy --conversation pending"); err != nil {
		t.Fatal(err)
	}
	if !LaunchPendingOrRunning("pending") || LiveIDs()["pending"] || LaunchPendingOrRunning("../pending") {
		t.Fatal("pending launch incorrectly treated as an owner or lost")
	}
}

func TestNativeStopChecksStartTokenBeforeSignalling(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	c := exec.Command("sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Process.Kill(); c.Wait() })
	pid := c.Process.Pid
	if err := StartDirect("session", pid, "sleep 30"); err != nil {
		t.Fatal(err)
	}
	wrong := Snapshot()["session"]
	wrong.StartToken += "-prior"
	if err := StopOwner("session", wrong); err == nil || !pidAlive(pid) {
		t.Fatal("stale relaunch confirmation accepted")
	}
	path := filepath.Join(readDir(), "session")
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(record), directPrefix, directPrefix+"different-", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if LiveIDs()["session"] {
		t.Fatal("mismatched process identity reported running")
	}
	if err := Kill("session"); err != nil {
		t.Fatal(err)
	}
	if !pidAlive(pid) {
		t.Fatal("stop signalled an unrelated process")
	}
	if _, ok := Snapshot()["session"]; ok {
		t.Fatal("mismatched record remained after stop")
	}
	if err := StartDirect("session", pid, "sleep 30"); err != nil {
		t.Fatal(err)
	}
	if !LiveIDs()["session"] {
		t.Fatal("native process was not running before stop")
	}
	if err := Kill("session"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for pidAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatal("native process did not stop")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if LiveIDs()["session"] {
		t.Fatal("exited process remains live before its parent reaps it")
	}
}

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err == nil {
		stat := strings.TrimSpace(string(out))
		return stat != "" && !strings.HasPrefix(stat, "Z")
	}
	err = syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
