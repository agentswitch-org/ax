package mux

import (
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func viewerProcess(pid int) viewerProc {
	dir := "/proc/" + strconv.Itoa(pid)
	st, err := os.Stat(dir)
	if err != nil {
		return viewerProc{uid: -1}
	}
	data, err := os.ReadFile(dir + "/stat")
	if err != nil {
		return viewerProc{uid: -1}
	}
	stat := string(data)
	fields := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(fields) < 6 {
		return viewerProc{uid: -1}
	}
	parent, _ := strconv.Atoi(fields[1])
	tty, _ := strconv.ParseInt(fields[4], 10, 64)
	tpgid, _ := strconv.Atoi(fields[5])
	uid := -1
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		uid = int(sys.Uid)
	}
	return viewerProc{
		parent:     parent,
		tty:        tty,
		foreground: tty != 0 && fields[2] == fields[5],
		tpgid:      tpgid,
		uid:        uid,
	}
}

func isDarwinLoginRoot(int, int) bool { return false }

func peerSocketCred(c *net.UnixConn) (uid, pid int, ok bool) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, false
	}
	if raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err != nil || cred.Pid <= 1 {
			return
		}
		uid, pid, ok = int(cred.Uid), int(cred.Pid), true
	}) != nil {
		return 0, 0, false
	}
	return uid, pid, ok
}

func terminalIdentity(root int, session, pane string) (string, string) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(root) + "/environ")
	if err != nil {
		return "", ""
	}
	return terminalEnv(data, session, pane)
}
