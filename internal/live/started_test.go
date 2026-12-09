package live

import (
	"os"
	"testing"
	"time"
)

func TestProcessStartTimeUsesKernelIdentity(t *testing.T) {
	pid := os.Getpid()
	first, second := ProcessStartedAt(pid), ProcessStartedAt(pid)
	if first.IsZero() || !first.Equal(second) || first.After(time.Now()) || first.Before(time.Now().Add(-time.Hour)) {
		t.Fatalf("current process start: first=%v second=%v", first, second)
	}
	for _, pid := range []int{0, -1, 99999999} {
		if got := ProcessStartedAt(pid); !got.IsZero() {
			t.Fatalf("unavailable process %d has start time %v", pid, got)
		}
	}
}
