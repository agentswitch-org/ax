//go:build unix

package adopt

import (
	"os/exec"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

func TestProcStartDoesNotCacheExitedProcess(t *testing.T) {
	before := time.Now().Add(-time.Second)
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	if start := live.ProcessStartedAt(pid); start.Before(before) || start.After(time.Now()) {
		t.Fatalf("unexpected process start: %v", start)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if start := live.ProcessStartedAt(pid); !start.IsZero() {
		t.Fatalf("exited process retained start time: %v", start)
	}
}
