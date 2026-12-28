//go:build !windows

package relayagent

import (
	"context"
	"testing"

	"github.com/agentswitch-org/ax/internal/service"
)

func TestLocalPTYResizeCoalescesAndNeverDropsUnderFullQueue(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lp := newLocalPTY(cancel)
	defer lp.close()

	// Enqueue data up to the exact frame queue cap while consumer is paused,
	// then send a rapid resize burst: latest geometry must survive and coalesce.
	for i := range ptyInputQueueFrames {
		if !lp.enqueueData([]byte{byte('a' + i%26)}) {
			t.Fatalf("enqueueData failed at frame %d", i)
		}
	}
	for _, sz := range [][2]uint16{{140, 42}, {110, 34}, {84, 26}, {72, 22}} {
		lp.enqueueResize(sz[0], sz[1])
	}
	// Invalid zero dimensions are ignored without clobbering pending geometry.
	lp.enqueueResize(0, 0)

	// Drain all queued frames plus the coalesced resize and verify exact order.
	var dataCount int
	var resizes [][2]uint16
	for dataCount < ptyInputQueueFrames || len(resizes) == 0 {
		ev, ok := lp.in.Pop(ctx)
		if !ok {
			t.Fatalf("input queue closed early: data=%d resizes=%v", dataCount, resizes)
		}
		if ev.Cols != 0 {
			resizes = append(resizes, [2]uint16{ev.Cols, ev.Rows})
		} else {
			dataCount++
		}
	}
	if len(resizes) != 1 || resizes[0] != [2]uint16{72, 22} {
		t.Fatalf("expected single coalesced resize 72x22 after full queue, got %v", resizes)
	}

	// Verify in-flight resize burst coalesces without prematurely popping Resize #2.
	lp.enqueueResize(160, 48)
	first, ok := lp.in.Pop(ctx)
	if !ok || first.Cols != 160 || first.Rows != 48 {
		t.Fatalf("expected first resize 160x48, got ok=%v %+v", ok, first)
	}
	// Simulate Resize #1 in flight while #2..#4 arrive.
	lp.enqueueResize(130, 40)
	lp.enqueueResize(100, 30)
	lp.enqueueResize(76, 22)
	next, ok := lp.in.Pop(ctx)
	if !ok || next.Cols != 76 || next.Rows != 22 {
		t.Fatalf("expected coalesced latest resize 76x22 (no premature #2), got ok=%v %+v", ok, next)
	}

	// Verify relative ordering across data -> burst resize -> data.
	if !lp.enqueueData([]byte("before")) {
		t.Fatal("enqueue before failed")
	}
	lp.enqueueResize(120, 36)
	lp.enqueueResize(96, 30)
	if !lp.enqueueData([]byte("after")) {
		t.Fatal("enqueue after failed")
	}
	var seq []service.TerminalInput
	for range 3 {
		ev, ok := lp.in.Pop(ctx)
		if !ok {
			t.Fatalf("unexpected close waiting for ordered events, got %+v", seq)
		}
		seq = append(seq, ev)
	}
	if string(seq[0].Data) != "before" || seq[1].Cols != 96 || seq[1].Rows != 30 || string(seq[2].Data) != "after" {
		t.Fatalf("ordering/coalescing mismatch: %+v", seq)
	}
}
