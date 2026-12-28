//go:build darwin || linux

package broker

import (
	"sync"
	"time"
)

// Only established viewers get scheduling slack. Discovery, handshakes and
// one-shot control operations retain their own, shorter deadlines.
const viewerTimeout = 15 * time.Second

const (
	viewerRawChunk    = 16 << 10
	viewerTTYChunk    = 64 << 10
	viewerRawSlots    = 64
	viewerTTYSlots    = 320 // reaches viewerQueueBudget even at worst-case unmergeable frame sizes
	viewerQueueBudget = maxFrame + viewerRawSlots*viewerRawChunk
)

// A queue owns its slices until take. Keep the normal path zero-copy and
// pack small bursts into larger chunks under pressure. Bound large paints
// separately: allow one maximum snapshot plus a full raw backlog.
type viewerQueue struct {
	mu         sync.Mutex
	ready      *sync.Cond
	frames     [][]byte
	head       int
	count      int
	bytes      int
	chunk      int
	packAt     int
	ack        bool
	dirty      bool        // server: deferred projected paint waiting for queue drain
	stale      bool        // client: obsolete frames discarded; awaiting redraw catch-up
	expired    bool        // client: stale catch-up exceeded viewerTimeout
	staleTimer *time.Timer // client: bounds stalled catch-up without polling
	closed     bool
}

func newViewerQueue() *viewerQueue {
	q := &viewerQueue{
		frames: make([][]byte, viewerRawSlots),
		chunk:  viewerRawChunk,
		packAt: 8,
	}
	q.ready = sync.NewCond(&q.mu)
	return q
}

func newTerminalQueue() *viewerQueue {
	q := &viewerQueue{
		frames: make([][]byte, viewerTTYSlots),
		chunk:  viewerTTYChunk,
		packAt: 8,
	}
	q.ready = sync.NewCond(&q.mu)
	return q
}

func (q *viewerQueue) push(data []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pushLocked(data)
}

func (q *viewerQueue) pushLocked(data []byte) bool {
	if q.closed {
		return false
	}
	if len(data) == 0 {
		// Mutations are serialized. An acknowledgement can pass queued
		// output, but never interrupt a frame already on the wire.
		if q.ack {
			return false
		}
		q.ack = true
		q.ready.Signal()
		return true
	}
	if q.bytes+len(data) > viewerQueueBudget {
		return false
	}
	tail := (q.head + q.count) % len(q.frames)
	if q.count >= q.packAt {
		last := (tail + len(q.frames) - 1) % len(q.frames)
		if len(q.frames[last])+len(data) <= q.chunk {
			q.frames[last] = append(q.frames[last], data...)
			q.bytes += len(data)
			return true
		}
	}
	if q.count == len(q.frames) {
		return false
	}
	q.frames[tail] = data
	q.count++
	q.bytes += len(data)
	q.ready.Signal()
	return true
}

// pushOrCatchUp keeps a viewport terminal draining its socket without blocking
// input acknowledgements. Once the bounded queue fills, discard obsolete
// output and arm one timeout so a permanently stuck terminal still disconnects.
func (q *viewerQueue) pushOrCatchUp(data []byte, timeout time.Duration, onExpire func()) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || q.expired {
		return false
	}
	if !q.stale {
		if q.pushLocked(data) {
			return true
		}
		for q.count > 0 {
			q.frames[q.head] = nil
			q.head = (q.head + 1) % len(q.frames)
			q.count--
		}
		q.bytes = 0
		q.stale = true
		q.ready.Signal()
		if timeout > 0 {
			var timer *time.Timer
			timer = time.AfterFunc(timeout, func() {
				q.mu.Lock()
				expired := q.staleTimer == timer && q.stale && !q.closed
				if expired {
					q.staleTimer = nil
					q.expired = true
				}
				q.mu.Unlock()
				if expired && onExpire != nil {
					onExpire()
				}
			})
			q.staleTimer = timer
		}
	}
	return true
}

// resume exits catch-up right before sending Op:"redraw" so the snapshot is
// queued whether the supervisor writes the snapshot before or after the ACK.
func (q *viewerQueue) resume(reset string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed || !q.stale {
		return
	}
	q.stale = false
	if q.staleTimer != nil {
		q.staleTimer.Stop()
		q.staleTimer = nil
	}
	if reset != "" {
		_ = q.pushLocked([]byte(reset))
	}
}

func (q *viewerQueue) isExpired() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.expired
}

func (q *viewerQueue) busy() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dirty || q.count >= 4 || q.bytes >= 256<<10
}

// markDirty defers new projected deltas without discarding already-queued
// frames (such as former-primary raw bytes, scroll history, or ACKs).
func (q *viewerQueue) markDirty() {
	q.mu.Lock()
	if !q.closed {
		q.dirty = true
		q.ready.Signal()
	}
	q.mu.Unlock()
}

func (q *viewerQueue) clearDirty() {
	q.mu.Lock()
	q.dirty = false
	q.mu.Unlock()
}

func (q *viewerQueue) take() ([]byte, bool) {
	data, _, ok := q.next()
	return data, ok
}

func (q *viewerQueue) next() ([]byte, bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for !q.ack && q.count == 0 && !((q.dirty || q.stale && !q.expired) && !q.closed) && !q.closed {
		q.ready.Wait()
	}
	if q.ack {
		q.ack = false
		return nil, false, true
	}
	if q.count > 0 {
		data := q.frames[q.head]
		q.frames[q.head] = nil
		q.head = (q.head + 1) % len(q.frames)
		q.count--
		q.bytes -= len(data)
		return data, false, true
	}
	if q.dirty && !q.closed {
		q.dirty = false
		return nil, true, true
	}
	if q.stale && !q.expired && !q.closed {
		if q.staleTimer != nil {
			q.staleTimer.Stop()
			q.staleTimer = nil
		}
		return nil, true, true
	}
	return nil, false, false
}

func (q *viewerQueue) finish() {
	q.mu.Lock()
	q.closed = true
	if q.staleTimer != nil {
		q.staleTimer.Stop()
		q.staleTimer = nil
	}
	q.ready.Signal()
	q.mu.Unlock()
}
