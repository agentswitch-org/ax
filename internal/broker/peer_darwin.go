package broker

import (
	"os"

	"golang.org/x/sys/unix"
)

func localPID(fd int) int {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil || int(cred.Uid) != os.Geteuid() {
		return 0
	}
	pid, err := unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	if err != nil {
		return 0
	}
	return pid
}

func parentOf(pid int) int {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || p == nil || int(p.Proc.P_pid) != pid {
		return 0
	}
	return int(p.Eproc.Ppid)
}

func terminalPID(pid int) bool {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && p != nil && int(p.Proc.P_pid) == pid && p.Eproc.Tdev != -1 && p.Eproc.Tpgid == p.Eproc.Pgid
}

// Observe exit without reaping: the leader's PID must remain reserved until
// the supervisor has cleared the private process group.
func waitForExit(pid int) error {
	q, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(q)
	unix.CloseOnExec(q)
	var change, event [1]unix.Kevent_t
	unix.SetKevent(&change[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	for {
		n, err := unix.Kevent(q, change[:], event[:], nil)
		if err == unix.EINTR {
			continue
		}
		if err == unix.ESRCH {
			return nil // already exited before registration
		}
		if err != nil {
			return err
		}
		if n != 0 {
			if event[0].Flags&unix.EV_ERROR != 0 && unix.Errno(event[0].Data) != unix.ESRCH {
				return unix.Errno(event[0].Data)
			}
			return nil
		}
	}
}
