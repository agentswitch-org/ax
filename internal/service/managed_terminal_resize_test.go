package service

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"
)

type fakeManagedStream struct {
	mu       sync.Mutex
	events   []string
	onResize func(cols, rows uint16) error
	onWrite  func(p []byte) error
}

func (f *fakeManagedStream) Read([]byte) (int, error) { return 0, io.EOF }
func (f *fakeManagedStream) Close() error             { return nil }
func (f *fakeManagedStream) Write(p []byte) (int, error) {
	f.mu.Lock()
	f.events = append(f.events, "write:"+string(p))
	fn := f.onWrite
	f.mu.Unlock()
	if fn != nil {
		if err := fn(p); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}
func (f *fakeManagedStream) Resize(cols, rows uint16) error {
	f.mu.Lock()
	f.events = append(f.events, fmt.Sprintf("resize:%dx%d", cols, rows))
	fn := f.onResize
	f.mu.Unlock()
	if fn != nil {
		return fn(cols, rows)
	}
	return nil
}

func (f *fakeManagedStream) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

func TestForwardManagedInputCoalescesBufferedResizesPreservingOrder(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	q := NewTerminalInputQueue(32, 64<<10)
	q.PushData(ctx, []byte("a"))
	q.PushResize(140, 42)
	q.PushResize(110, 34)
	q.PushResize(80, 24)
	q.PushData(ctx, []byte("b"))
	q.PushResize(120, 36)
	q.PushResize(100, 30)
	q.Close()

	var consumed int
	stream := &fakeManagedStream{}
	forwardManagedInput(ctx, cancel, stream, q, func(n int) { consumed += n })

	want := []string{"write:a", "resize:80x24", "write:b", "resize:100x30"}
	if got := stream.snapshot(); !slices.Equal(got, want) || consumed != 2 {
		t.Fatalf("events=%v consumed=%d, want %v (consumed=2)", got, consumed, want)
	}
}

func TestForwardManagedInputCoalescesInFlightBurstWithoutPrematurePop(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	q := NewTerminalInputQueue(32, 64<<10)
	inFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var once sync.Once

	stream := &fakeManagedStream{
		onResize: func(cols, rows uint16) error {
			once.Do(func() {
				close(inFirst)
				<-releaseFirst
			})
			return nil
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		forwardManagedInput(ctx, cancel, stream, q, nil)
	}()

	// Trigger Resize #1 and hold it in flight.
	q.PushResize(140, 42)
	select {
	case <-inFirst:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first resize")
	}

	// Enqueue an entire burst + data + trailing burst while Resize #1 is blocked.
	q.PushResize(120, 36)
	q.PushResize(100, 30)
	q.PushResize(80, 24)
	if !q.PushData(ctx, []byte("x")) {
		t.Fatal("PushData failed")
	}
	q.PushResize(92, 28)
	q.PushResize(72, 22)
	q.Close()

	close(releaseFirst)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forwardManagedInput")
	}

	want := []string{"resize:140x42", "resize:80x24", "write:x", "resize:72x22"}
	if got := stream.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("events=%v, want %v", got, want)
	}
}

func TestTerminalInputQueueLargeSingleFrameDoesNotDeadlock(t *testing.T) {
	q := NewTerminalInputQueue(2, 16)
	large := make([]byte, 64)
	large[0] = 'Z'
	if !q.PushData(t.Context(), large) {
		t.Fatal("expected single oversized frame on empty queue to succeed")
	}
	// A second data frame must wait until the first is popped (or ctx cancels).
	waitCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	if q.PushData(waitCtx, []byte("second")) {
		t.Fatal("expected second data frame to wait while byte cap exceeded")
	}
	ev, ok := q.Pop(t.Context())
	if !ok || len(ev.Data) != 64 || ev.Data[0] != 'Z' {
		t.Fatalf("unexpected popped frame: ok=%v len=%d", ok, len(ev.Data))
	}
	if !q.PushData(t.Context(), []byte("second")) {
		t.Fatal("expected push to succeed after drain")
	}
}

func writeSSHResizeFrame(t *testing.T, w io.Writer, cols, rows uint16) {
	t.Helper()
	var frame [8]byte
	binary.BigEndian.PutUint16(frame[4:], cols)
	binary.BigEndian.PutUint16(frame[6:], rows)
	if _, err := w.Write(frame[:]); err != nil {
		t.Fatal(err)
	}
}

func writeSSHDataFrame(t *testing.T, w io.Writer, data []byte) {
	t.Helper()
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(data)))
	if _, err := w.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
}

type sshResizeEOF chan struct{}

func (eof sshResizeEOF) Read([]byte) (int, error) {
	close(eof)
	return 0, io.EOF
}

func TestReadManagedInputCoalescesSSHResizeBurstsAndPreservesOrder(t *testing.T) {
	pr, pw := io.Pipe()
	defer pr.Close()

	// The pipe write only confirms byte delivery. The reader requests the
	// next header (and reaches EOF) after queuing the final resize.
	eof := make(sshResizeEOF)
	input := io.MultiReader(pr, eof)
	inFirst := make(chan struct{})
	var once sync.Once
	stream := &fakeManagedStream{
		onResize: func(cols, rows uint16) error {
			once.Do(func() {
				close(inFirst)
				<-eof
			})
			return nil
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- readManagedInput(t.Context(), input, stream)
	}()

	// Send Resize #1 and wait until client.Resize is actively blocked.
	writeSSHResizeFrame(t, pw, 140, 42)
	select {
	case <-inFirst:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SSH resize #1")
	}

	// Send rapid resize burst + data + trailing resize burst while Resize #1 blocks.
	writeSSHResizeFrame(t, pw, 120, 36)
	writeSSHResizeFrame(t, pw, 100, 30)
	writeSSHResizeFrame(t, pw, 80, 24)
	writeSSHDataFrame(t, pw, []byte("hi"))
	writeSSHResizeFrame(t, pw, 96, 30)
	writeSSHResizeFrame(t, pw, 72, 22)
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("readManagedInput failed: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for readManagedInput")
	}

	want := []string{"resize:140x42", "resize:80x24", "write:hi", "resize:72x22"}
	if got := stream.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("SSH events=%v, want %v", got, want)
	}
}

func TestReadManagedInputErrorsAndFastExitOnClientFailure(t *testing.T) {
	t.Run("invalid-dimensions", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() {
			writeSSHResizeFrame(t, pw, 10, 2)
			pw.Close()
		}()
		err := readManagedInput(t.Context(), pr, &fakeManagedStream{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput, got %v", err)
		}
	})

	t.Run("oversized-frame", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() {
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], maxTerminalInput+1)
			_, _ = pw.Write(hdr[:])
			pw.Close()
		}()
		err := readManagedInput(t.Context(), pr, &fakeManagedStream{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput, got %v", err)
		}
	})

	t.Run("client-error-does-not-wait-on-blocked-reader", func(t *testing.T) {
		pr, pw := io.Pipe()
		defer pw.Close()
		defer pr.Close()
		boom := errors.New("broker closed")
		stream := &fakeManagedStream{
			onResize: func(uint16, uint16) error { return boom },
		}
		errCh := make(chan error, 1)
		go func() {
			errCh <- readManagedInput(t.Context(), pr, stream)
		}()
		writeSSHResizeFrame(t, pw, 100, 30)
		// Leave pw open (reader stays blocked on next ReadFull).
		select {
		case err := <-errCh:
			if !errors.Is(err, boom) {
				t.Fatalf("expected %v, got %v", boom, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("readManagedInput hung waiting on blocked stdin after client failure")
		}
	})
}
