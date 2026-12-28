//go:build windows

package live

import (
	"os"
	"strconv"

	"golang.org/x/sys/windows"
)

const hardKill = true

func terminate(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func terminateForce(pid int) error { return terminate(pid) }

func processStartToken(pid int) string {
	if pid <= 0 || uint64(pid) > 1<<32-1 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil || exit.HighDateTime != 0 || exit.LowDateTime != 0 {
		return ""
	}
	return "winfiletime:" + strconv.FormatInt(creation.Nanoseconds(), 10)
}

// IsAncestorPID is a no-op on Windows.
func IsAncestorPID(ancestor, pid int) bool { return false }

// Managed PTYs and native journal observations are Unix-only.
func CallerAncestors() []int { return nil }
