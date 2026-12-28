//go:build darwin

package live

import (
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDarwinProcArgs2ParsingAndTransientClassification(t *testing.T) {
	// Construct a valid kern.procargs2 buffer: argc=3, exe="/usr/local/bin/ax", padding NULs, 3 argv entries.
	var buf []byte
	buf = binary.NativeEndian.AppendUint32(buf, 3)
	buf = append(buf, "/usr/local/bin/ax\x00\x00\x00"...)
	buf = append(buf, "ax\x00hookstate\x00working\x00EXTRA=1\x00"...)
	exe, argv := parseProcArgs2(buf)
	if exe != "/usr/local/bin/ax" || !slices.Equal(argv, []string{"ax", "hookstate", "working"}) {
		t.Fatalf("parseProcArgs2 = (%q, %q)", exe, argv)
	}
	if got := parseProcArgs2Exe(buf); got != exe {
		t.Fatalf("parseProcArgs2Exe = %q, want %q", got, exe)
	}
	// Include a zero-filled mid-exec stack snapshot (argc=3 followed by NULs)
	// observed from XNU before exec_copyout_strings finishes.
	zeroMidExec := make([]byte, 56)
	binary.NativeEndian.PutUint32(zeroMidExec, 3)
	for _, malformed := range [][]byte{nil, {1, 2, 3}, {1, 0, 0, 0, 'a'}, {0, 0, 0, 0, 0}, zeroMidExec} {
		gotExe, gotArgv := parseProcArgs2(malformed)
		if gotExe != "" || gotArgv != nil {
			t.Fatalf("malformed %x parsed as (%q, %q)", malformed, gotExe, gotArgv)
		}
		if got := parseProcArgs2Exe(malformed); got != "" {
			t.Fatalf("parseProcArgs2Exe(%x) = %q, want empty", malformed, got)
		}
	}

	pid := os.Getpid()
	for _, transient := range []error{unix.EIO, unix.EINVAL, unix.ENOMEM} {
		if !isTransientProcArgs2Err(pid, transient) {
			t.Fatalf("expected %v on live owned process to be transient", transient)
		}
		if err := procArgs2Err(pid, transient); !errors.Is(err, ErrProcessReadTransient) || !errors.Is(err, transient) {
			t.Fatalf("procArgs2Err(%d, %v) = %v, want wrapped transient", pid, transient, err)
		}
	}
	for _, permanent := range []error{unix.EPERM, unix.ESRCH} {
		if isTransientProcArgs2Err(pid, permanent) {
			t.Fatalf("%v must never be classified as transient", permanent)
		}
		if err := procArgs2Err(pid, permanent); errors.Is(err, ErrProcessReadTransient) || !errors.Is(err, permanent) {
			t.Fatalf("procArgs2Err(%d, %v) = %v, want unwrapped permanent", pid, permanent, err)
		}
	}
	if os.Geteuid() != 0 {
		for _, err := range []error{unix.EINVAL, unix.ENOMEM} {
			if isTransientProcArgs2Err(1, err) || errors.Is(procArgs2Err(1, err), ErrProcessReadTransient) {
				t.Fatalf("foreign-owned PID 1 %v must never be classified as transient", err)
			}
		}
	}
	if isTransientProcArgs2Err(99999999, unix.EIO) || errors.Is(procArgs2Err(99999999, unix.EINVAL), ErrProcessReadTransient) {
		t.Fatal("missing PID must never be classified as transient")
	}

	// Live child undergoing macOS /bin/sh -> shell in-place exec must either
	// return a non-empty executable path or classify mid-exec reads as transient.
	for range 25 {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read -r line")
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exe, err := ProcessExePathErr(cmd.Process.Pid)
		_ = in.Close()
		_ = cmd.Wait()
		if err == nil && exe == "" {
			t.Fatal("ProcessExePathErr returned empty exe with nil error")
		}
		if err != nil && !errors.Is(err, ErrProcessReadTransient) {
			t.Fatalf("live in-place exec returned non-transient error: %v", err)
		}
	}
}
