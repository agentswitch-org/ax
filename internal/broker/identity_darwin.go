package broker

import "golang.org/x/sys/unix"

// foregroundChild returns zero while the wrapper is still starting, and
// -1 for an ambiguous or unverifiable owner. Query just its PTY group.
func foregroundChild(pid int) int {
	group, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pid)
	if err != nil {
		return -1
	}
	child := 0
	hasChildren := false
	for _, p := range group {
		if int(p.Eproc.Ppid) != pid {
			continue
		}
		if int(p.Eproc.Pgid) != pid || int(p.Eproc.Tpgid) != pid {
			return -1
		}
		hasChildren = true
		child = selectClient(child, int(p.Proc.P_pid))
		if child < 0 {
			return -1
		}
	}
	if hasChildren && child == 0 {
		return -1
	}
	return child
}
