//go:build !windows

package serve

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestPaneResizeCoalescerCollapsesBurstsAndSkipsSupersededWork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		mu       sync.Mutex
		applied  []string
		emitted  []string
		step     int
		inStep1  = make(chan struct{})
		goStep1  = make(chan struct{})
		inStep2  = make(chan struct{})
		goStep2  = make(chan struct{})
		doneEmit = make(chan struct{}, 4)
	)

	w := startPaneResizeCoalescer(ctx, func(c *paneResizeCoalescer, req paneResizeReq) bool {
		mu.Lock()
		step++
		cur := step
		mu.Unlock()

		if cur == 1 {
			// Simulate pre-resize queryTmuxPaneState taking time while newer
			// resizes arrive: takePending() upgrades directly to the newest size.
			close(inStep1)
			<-goStep1
			if newer, ok := c.takePending(); ok {
				req = newer
			}
		}

		mu.Lock()
		applied = append(applied, fmt.Sprintf("%dx%d#%d", req.cols, req.rows, req.seq))
		mu.Unlock()

		if cur == 1 {
			// Simulate resize-window running while another burst arrives:
			// hasPendingNow() skips superseded post-resize query/emit.
			close(inStep2)
			<-goStep2
		}

		if !c.hasPendingNow() {
			mu.Lock()
			emitted = append(emitted, fmt.Sprintf("%dx%d#%d", req.cols, req.rows, req.seq))
			mu.Unlock()
			doneEmit <- struct{}{}
		}
		return true
	})
	defer w.stop()

	// Burst #1: 105x32 -> 92x28 -> 80x24 while pre-query runs.
	w.enqueue(105, 32, 1)
	select {
	case <-inStep1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker step 1")
	}
	w.enqueue(92, 28, 2)
	w.enqueue(80, 24, 3)
	// Out-of-order lower seq must not clobber seq 3.
	w.enqueue(110, 34, 2)
	// Invalid zero dimensions ignored.
	w.enqueue(0, 24, 99)
	close(goStep1)

	select {
	case <-inStep2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker resize phase")
	}

	// Burst #2 arrives while 80x24 is executing (including out-of-range clamp check).
	w.enqueue(76, 22, 4)
	w.enqueue(10, 2, 5) // clamps to 20x5
	close(goStep2)

	select {
	case <-doneEmit:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for final pane_size emit")
	}

	w.stop()

	mu.Lock()
	gotApplied := slices.Clone(applied)
	gotEmitted := slices.Clone(emitted)
	mu.Unlock()

	// 105x32 and 92x28 were skipped before resize-window; 76x22 collapsed into 20x5;
	// superseded 80x24 skipped post-resize emit so only the final 20x5#5 emitted.
	wantApplied := []string{"80x24#3", "20x5#5"}
	wantEmitted := []string{"20x5#5"}
	if !slices.Equal(gotApplied, wantApplied) {
		t.Fatalf("applied=%v, want %v", gotApplied, wantApplied)
	}
	if !slices.Equal(gotEmitted, wantEmitted) {
		t.Fatalf("emitted=%v, want %v", gotEmitted, wantEmitted)
	}
}

func TestPaneResizeCoalescerStopsOnOwnershipFailure(t *testing.T) {
	calls := 0
	done := make(chan struct{})
	w := startPaneResizeCoalescer(t.Context(), func(_ *paneResizeCoalescer, _ paneResizeReq) bool {
		calls++
		close(done)
		return false
	})
	w.enqueue(100, 30, 1)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker")
	}
	w.stop()
	w.enqueue(80, 24, 2)
	if calls != 1 {
		t.Fatalf("expected worker to stop after ownership failure, calls=%d", calls)
	}
}
