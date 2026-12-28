package broker

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func localPID(fd int) int {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil || int(cred.Uid) != os.Geteuid() {
		return 0
	}
	return int(cred.Pid)
}

func linuxProcStat(pid string) []string {
	data, err := os.ReadFile("/proc/" + pid + "/stat")
	stat := string(data)
	end := strings.LastIndex(stat, ") ")
	if err != nil || end < 0 {
		return nil
	}
	return strings.Fields(stat[end+2:])
}

func parentOf(pid int) int {
	fields := linuxProcStat(strconv.Itoa(pid))
	if len(fields) < 2 {
		return 0
	}
	parent, _ := strconv.Atoi(fields[1])
	return parent
}

func terminalPID(pid int) bool {
	// comm can contain spaces and parentheses. Fields 5, 7, 8 are the
	// process group, controlling tty and foreground process group.
	fields := linuxProcStat(strconv.Itoa(pid))
	return len(fields) >= 6 && fields[4] != "0" && fields[2] == fields[5]
}

func waitForExit(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}
