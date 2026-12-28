package finder

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestTimedOutReaderBlocksReplacement(t *testing.T) {
	tty, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	if sharedTTY != nil || sharedDone != nil {
		t.Fatal("test requires idle terminal")
	}
	done := make(chan struct{})
	sharedTTY, sharedDone, sharedStop = tty, done, make(chan struct{})
	sharedCancel = func() { tty.Close(); waitReaderExit(done) }
	if shutdownInput() || shutdownInput() {
		t.Error("timeout released the outstanding reader")
	}
	if replacement, _, _, err := sharedInput(); replacement != nil || !errors.Is(err, errInputReaderBusy) {
		t.Errorf("replacement during shutdown = %v, %v", replacement, err)
	}
	close(done)
	if !shutdownInput() || sharedDone != nil {
		t.Fatal("reader exit did not release input")
	}
}

func TestWaitReaderExitBounded(t *testing.T) {
	start := time.Now()
	if waitReaderExit(make(chan struct{})) {
		t.Fatal("waitReaderExit reported exit for a reader that never signaled")
	}
	if waited := time.Since(start); waited > 10*inputShutdownTimeout {
		t.Fatalf("waitReaderExit gave up after %v; bound is %v", waited, inputShutdownTimeout)
	}

	exited := make(chan struct{})
	close(exited)
	if !waitReaderExit(exited) {
		t.Fatal("waitReaderExit missed an already-exited reader")
	}
}
