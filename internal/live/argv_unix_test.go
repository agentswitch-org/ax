//go:build darwin || linux

package live

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"
)

func TestProcessImageAndErrorClassification(t *testing.T) {
	pid := os.Getpid()
	exe, argv, err := ProcessImage(pid)
	if err != nil {
		t.Fatalf("ProcessImage(%d): %v", pid, err)
	}
	if exe == "" || exe != ProcessExePath(pid) {
		t.Fatalf("ProcessImage exe = %q, ProcessExePath = %q", exe, ProcessExePath(pid))
	}
	if len(argv) == 0 || !slices.Equal(argv, ProcessArgv(pid)) {
		t.Fatalf("ProcessImage argv = %q, ProcessArgv = %q", argv, ProcessArgv(pid))
	}
	exeOnly, err := ProcessExePathErr(pid)
	if err != nil || exeOnly != exe {
		t.Fatalf("ProcessExePathErr(%d) = (%q, %v), want %q", pid, exeOnly, err, exe)
	}

	// Invalid and non-existent PIDs must fail closed and never be marked transient.
	for _, bad := range []int{-1, 0, 99999999} {
		if gotExe, gotArgv, err := ProcessImage(bad); err == nil || gotExe != "" || gotArgv != nil || errors.Is(err, ErrProcessReadTransient) {
			t.Fatalf("ProcessImage(%d) = (%q, %q, %v), want non-transient error", bad, gotExe, gotArgv, err)
		}
		if gotExe, err := ProcessExePathErr(bad); err == nil || gotExe != "" || errors.Is(err, ErrProcessReadTransient) {
			t.Fatalf("ProcessExePathErr(%d) = (%q, %v), want non-transient error", bad, gotExe, err)
		}
	}

	// An exited process must never be classified as a transient mid-exec failure.
	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	deadPID := cmd.Process.Pid
	if _, _, err := ProcessImage(deadPID); err == nil || errors.Is(err, ErrProcessReadTransient) {
		t.Fatalf("ProcessImage(exited %d) = %v, want non-transient error", deadPID, err)
	}
}
