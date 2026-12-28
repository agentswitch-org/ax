package service

import (
	"bytes"
	"context"
	"sync"
)

// TerminalInputQueue buffers ordered terminal input frames while coalescing
// consecutive resize events in place so latest geometry always wins without
// reordering relative to input bytes or dropping resizes under a full data queue.
type TerminalInputQueue struct {
	mu           sync.Mutex
	space        *sync.Cond
	ready        chan struct{}
	items        []TerminalInput
	queuedFrames int
	queuedBytes  int
	maxFrames    int
	maxBytes     int
	closed       bool
}

// NewTerminalInputQueue creates a coalescing terminal input queue bounded by
// maxFrames and maxBytes for data frames (non-positive values mean unbounded).
func NewTerminalInputQueue(maxFrames, maxBytes int) *TerminalInputQueue {
	q := &TerminalInputQueue{
		ready:     make(chan struct{}, 1),
		maxFrames: maxFrames,
		maxBytes:  maxBytes,
	}
	q.space = sync.NewCond(&q.mu)
	return q
}

func (q *TerminalInputQueue) signalReadyLocked() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// PushResize enqueues or coalesces a terminal resize without blocking.
// Invalid zero dimensions are ignored.
func (q *TerminalInputQueue) PushResize(cols, rows uint16) {
	if cols == 0 || rows == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	if n := len(q.items); n > 0 && q.items[n-1].Cols != 0 {
		q.items[n-1] = TerminalInput{Cols: cols, Rows: rows}
	} else {
		q.items = append(q.items, TerminalInput{Cols: cols, Rows: rows})
	}
	q.signalReadyLocked()
}

// TryPushData enqueues data without blocking. It returns false if the queue is
// closed or adding data would exceed the configured frame/byte caps.
func (q *TerminalInputQueue) TryPushData(data []byte) bool {
	if len(data) == 0 {
		return true
	}
	cp := bytes.Clone(data)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	if (q.maxFrames > 0 && q.queuedFrames >= q.maxFrames) ||
		(q.maxBytes > 0 && q.queuedBytes+len(cp) > q.maxBytes) {
		return false
	}
	q.items = append(q.items, TerminalInput{Data: cp})
	q.queuedFrames++
	q.queuedBytes += len(cp)
	q.signalReadyLocked()
	return true
}

// PushData enqueues data, waiting for queue space when buffered data is at cap
// while never deadlocking on a single oversized frame when no data is queued.
func (q *TerminalInputQueue) PushData(ctx context.Context, data []byte) bool {
	if len(data) == 0 {
		return true
	}
	cp := bytes.Clone(data)
	var stop func() bool
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	q.mu.Lock()
	defer q.mu.Unlock()
	for !q.closed && ctx.Err() == nil && q.queuedFrames > 0 &&
		((q.maxFrames > 0 && q.queuedFrames >= q.maxFrames) ||
			(q.maxBytes > 0 && q.queuedBytes+len(cp) > q.maxBytes)) {
		if stop == nil {
			stop = context.AfterFunc(ctx, func() {
				q.mu.Lock()
				q.space.Broadcast()
				q.mu.Unlock()
			})
		}
		q.space.Wait()
	}
	if q.closed || ctx.Err() != nil {
		return false
	}
	q.items = append(q.items, TerminalInput{Data: cp})
	q.queuedFrames++
	q.queuedBytes += len(cp)
	q.signalReadyLocked()
	return true
}

// Ready returns a channel signaled whenever an event is available or the queue closes.
func (q *TerminalInputQueue) Ready() <-chan struct{} {
	return q.ready
}

// TryPop removes and returns the oldest queued event without blocking.
// closed is true only when the queue is closed and drained.
func (q *TerminalInputQueue) TryPop() (ev TerminalInput, ok bool, closed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		if q.closed {
			q.signalReadyLocked()
			return TerminalInput{}, false, true
		}
		return TerminalInput{}, false, false
	}
	ev = q.items[0]
	q.items[0] = TerminalInput{}
	q.items = q.items[1:]
	if len(q.items) == 0 {
		q.items = q.items[:0]
	} else if cap(q.items) > 256 && len(q.items) <= cap(q.items)/4 {
		q.items = append([]TerminalInput(nil), q.items...)
	}
	if ev.Cols == 0 {
		q.queuedFrames--
		q.queuedBytes -= len(ev.Data)
		q.space.Broadcast()
	}
	if len(q.items) > 0 || q.closed {
		q.signalReadyLocked()
	}
	return ev, true, false
}

// Pop waits for and removes the next queued event, or returns false when ctx is
// canceled or the queue is closed and drained.
func (q *TerminalInputQueue) Pop(ctx context.Context) (TerminalInput, bool) {
	for {
		if ctx.Err() != nil {
			return TerminalInput{}, false
		}
		if ev, ok, closed := q.TryPop(); ok {
			return ev, true
		} else if closed {
			return TerminalInput{}, false
		}
		select {
		case <-ctx.Done():
			return TerminalInput{}, false
		case <-q.ready:
		}
	}
}

// Close closes the queue while allowing queued events to drain.
func (q *TerminalInputQueue) Close() {
	q.mu.Lock()
	if !q.closed {
		q.closed = true
		q.space.Broadcast()
		q.signalReadyLocked()
	}
	q.mu.Unlock()
}

// Discard closes the queue and immediately drops any unread buffered events.
func (q *TerminalInputQueue) Discard() {
	q.mu.Lock()
	q.closed = true
	q.items = nil
	q.queuedFrames = 0
	q.queuedBytes = 0
	q.space.Broadcast()
	q.signalReadyLocked()
	q.mu.Unlock()
}
