package live

import (
	"os"
	"testing"
)

func TestClaimExcludesAnotherLauncherAndReleases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	release, err := Claim("session")
	if err != nil {
		t.Fatal(err)
	}
	if second, err := Claim("session"); err == nil {
		second()
		release()
		t.Fatal("two launchers acquired one session")
	}
	release()
	again, err := Claim("session")
	if err != nil {
		t.Fatal(err)
	}
	again()
	for _, id := range []string{"", "..", "../session", "dir/session", "dir\\session"} {
		if release, err := Claim(id); err == nil {
			release()
			t.Fatalf("unsafe ID %q accepted", id)
		}
	}
}

func TestDirectIdentityRejectsReusedPID(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := StartDirect("native", os.Getpid(), "fixture"); err != nil {
		t.Fatal(err)
	}
	e := Snapshot()["native"]
	if !Running(e) {
		t.Fatal("current process identity not verified")
	}
	e.StartToken = directPrefix + "different-start-token"
	if Running(e) {
		t.Fatal("reused PID accepted")
	}
}
