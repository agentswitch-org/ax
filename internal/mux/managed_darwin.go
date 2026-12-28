package mux

import (
	"bytes"
	"encoding/binary"
	"net"

	"golang.org/x/sys/unix"
)

func viewerProcess(pid int) viewerProc {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || p == nil || int(p.Proc.P_pid) != pid || p.Eproc.Tdev == -1 {
		return viewerProc{uid: -1}
	}
	return viewerProc{
		parent:     int(p.Eproc.Ppid),
		tty:        int64(p.Eproc.Tdev),
		foreground: p.Eproc.Pgid == p.Eproc.Tpgid,
		tpgid:      int(p.Eproc.Tpgid),
		uid:        int(p.Eproc.Ucred.Uid),
	}
}

func isDarwinLoginRoot(pid, uid int) bool {
	p, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || p == nil || int(p.Proc.P_pid) != pid || p.Eproc.Tdev == -1 {
		return false
	}
	if int(p.Eproc.Ucred.Uid) != 0 || int(p.Eproc.Pcred.P_ruid) != uid {
		return false
	}
	var name [len(p.Proc.P_comm)]byte
	n := 0
	for ; n < len(p.Proc.P_comm) && p.Proc.P_comm[n] != 0; n++ {
		name[n] = byte(p.Proc.P_comm[n])
	}
	return string(name[:n]) == "login"
}

func peerSocketCred(c *net.UnixConn) (uid, pid int, ok bool) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, 0, false
	}
	if raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		if err != nil {
			return
		}
		p, err := unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
		if err != nil || p <= 1 {
			return
		}
		uid, pid, ok = int(cred.Uid), p, true
	}) != nil {
		return 0, 0, false
	}
	return uid, pid, ok
}

func terminalIdentity(root int, session, pane string) (string, string) {
	data, err := unix.SysctlRaw("kern.procargs2", root)
	if err != nil || len(data) < 5 {
		return "", ""
	}
	argc := int(binary.NativeEndian.Uint32(data))
	_, data, ok := bytes.Cut(data[4:], []byte{0})
	if !ok || argc <= 0 || argc > 4096 {
		return "", ""
	}
	data = bytes.TrimLeft(data, "\x00")
	for range argc {
		_, data, ok = bytes.Cut(data, []byte{0})
		if !ok {
			return "", ""
		}
	}
	return terminalEnv(data, session, pane)
}
