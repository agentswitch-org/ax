//go:build unix

package adopt

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

func linuxProcessClock(t *testing.T) time.Time {
	t.Helper()
	stat, err := os.ReadFile("/proc/stat")
	if err != nil {
		t.Fatal(err)
	}
	var boot int64
	_, field, ok := strings.Cut(string(stat), "\nbtime ")
	if _, err := fmt.Sscan(field, &boot); !ok || err != nil || boot <= 0 {
		t.Fatalf("invalid kernel boot time: %v", err)
	}
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		t.Fatal(err)
	}
	field, _, _ = strings.Cut(string(data), " ")
	uptime, err := time.ParseDuration(field + "s")
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(boot, 0).Add(uptime)
}

func TestProcStartDoesNotCacheExitedProcess(t *testing.T) {
	before := time.Now().Add(-time.Second)
	if runtime.GOOS == "linux" {
		before = linuxProcessClock(t)
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	start := live.ProcessStartedAt(pid)
	after := time.Now()
	if runtime.GOOS == "linux" {
		after = linuxProcessClock(t)
	}
	if start.Before(before) || start.After(after) || start.After(time.Now()) {
		t.Fatalf("process start %v outside launch interval %v to %v", start, before, after)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if start := live.ProcessStartedAt(pid); !start.IsZero() {
		t.Fatalf("exited process retained start time: %v", start)
	}
}
