package live

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNativeSnapshotTracksIdentityWithoutHeartbeat(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	command := "fixture --argument\twith-tab"
	if err := StartDirect("session", os.Getpid(), command); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(filepath.Join(readDir(), "session"), old, old); err != nil {
		t.Fatal(err)
	}
	e, ok := Snapshot()["session"]
	if !ok || e.Cmd != command || e.PID != os.Getpid() || e.StartToken != directPrefix+processStartToken(os.Getpid()) || !LiveIDs()["session"] {
		t.Fatalf("native identity lost: %+v", e)
	}
	Remove("session")
	if _, ok := Snapshot()["session"]; ok {
		t.Fatal("removed session still present")
	}
}

func TestSnapshotIgnoresLegacyAndMalformedRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for name, record := range map[string]string{
		"legacy-no-pid": "123\tlegacy command",
		"legacy-pid":    fmt.Sprintf("123\t%d\tax run session", os.Getpid()),
		"legacy-token":  fmt.Sprintf("123\t%d\t%s\tax run session", os.Getpid(), processStartToken(os.Getpid())),
		"missing-token": "0\t123\tdirect:\tfixture",
		"bad-pid":       "0\tinvalid\tdirect:token\tfixture",
		"zero-pid":      "0\t0\tdirect:token\tfixture",
		"negative-pid":  "0\t-1\tdirect:token\tfixture",
		"empty":         "",
	} {
		if err := os.WriteFile(filepath.Join(dir(), name), []byte(record), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir(), "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := Snapshot(); len(got) != 0 {
		t.Fatalf("unverified records accepted: %+v", got)
	}
	for _, e := range []Entry{{}, {PID: os.Getpid()}, {PID: os.Getpid(), StartToken: processStartToken(os.Getpid())}, {PID: 99999999, StartToken: directPrefix}} {
		if Running(e) {
			t.Fatalf("unverified identity reported running: %+v", e)
		}
	}
}

func TestDeadNativeRecordIsAvailableForExitDetection(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := os.WriteFile(filepath.Join(dir(), "exited"), []byte("0\t99999999\tdirect:missing-process\tfixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if e, ok := Snapshot()["exited"]; !ok || Running(e) || LiveIDs()["exited"] {
		t.Fatalf("dead identity = %+v, present %v", e, ok)
	}
	if err := Kill("exited"); err != nil {
		t.Fatal(err)
	}
	if _, ok := Snapshot()["exited"]; ok {
		t.Fatal("stale record remained after stop")
	}
}
