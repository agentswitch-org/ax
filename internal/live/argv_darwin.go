package live

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

const (
	darwinProcZombie = 5
	darwinProcWExit  = 0x2000 // P_WEXIT in <sys/proc.h>
)

func procArgs2Err(pid int, err error) error {
	if isTransientProcArgs2Err(pid, err) {
		return fmt.Errorf("%w: %w", ErrProcessReadTransient, err)
	}
	return err
}

func readProcArgs2(pid int) ([]byte, error) {
	if pid <= 0 {
		return nil, unix.EINVAL
	}
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, procArgs2Err(pid, err)
	}
	if len(b) < 5 {
		return nil, procArgs2Err(pid, unix.EINVAL)
	}
	return b, nil
}

// On Darwin, kern.procargs2 can return EIO (vm_map_read_user during exec),
// EINVAL (empty/zeroed argslen or stack before exec_copyout_strings finishes),
// or ENOMEM (argslen grew between sysctl size and data probes during exec)
// while the target is still a live, non-exiting process owned by this user.
func isTransientProcArgs2Err(pid int, err error) bool {
	switch {
	case errors.Is(err, unix.EIO),
		errors.Is(err, unix.EINVAL),
		errors.Is(err, unix.ENOMEM),
		errors.Is(err, unix.EAGAIN),
		errors.Is(err, unix.EBUSY),
		errors.Is(err, unix.EINTR):
	default:
		return false
	}
	kp, kerr := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if kerr != nil || kp == nil || int(kp.Proc.P_pid) != pid {
		return false
	}
	if kp.Proc.P_stat == darwinProcZombie || kp.Proc.P_flag&darwinProcWExit != 0 {
		return false
	}
	if kp.Proc.P_starttime.Sec == 0 && kp.Proc.P_starttime.Usec == 0 {
		return false
	}
	return int(kp.Eproc.Ucred.Uid) == os.Geteuid()
}

func parseProcArgs2Exe(b []byte) string {
	if len(b) < 5 {
		return ""
	}
	body := b[4:]
	end := bytes.IndexByte(body, 0)
	if end <= 0 {
		return ""
	}
	return string(body[:end])
}

func parseProcArgs2(b []byte) (string, []string) {
	if len(b) < 5 {
		return "", nil
	}
	n := int(binary.NativeEndian.Uint32(b))
	body := b[4:]
	end := bytes.IndexByte(body, 0)
	if end < 0 {
		return "", nil
	}
	var exe string
	if end > 0 {
		exe = string(body[:end])
	}
	var argv []string
	if n > 0 && n <= 4096 {
		argv = nulArgs(bytes.TrimLeft(body[end:], "\x00"), n)
	}
	return exe, argv
}

func processImage(pid int) (string, []string, error) {
	b, err := readProcArgs2(pid)
	if err != nil {
		return "", nil, err
	}
	exe, argv := parseProcArgs2(b)
	if exe == "" {
		return "", nil, procArgs2Err(pid, unix.EINVAL)
	}
	return exe, argv, nil
}

func processExePathErr(pid int) (string, error) {
	b, err := readProcArgs2(pid)
	if err != nil {
		return "", err
	}
	exe := parseProcArgs2Exe(b)
	if exe == "" {
		return "", procArgs2Err(pid, unix.EINVAL)
	}
	return exe, nil
}

func processArgv(pid int) []string {
	_, argv, _ := processImage(pid)
	return argv
}

func processExePath(pid int) string {
	exe, _ := processExePathErr(pid)
	return exe
}
