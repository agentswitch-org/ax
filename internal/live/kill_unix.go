//go:build unix

package live

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const hardKill = false

func terminate(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }

func terminateForce(pid int) error { return syscall.Kill(pid, syscall.SIGKILL) }

func processStartToken(pid int) string {
	if pid <= 0 {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return kernelProcessStartToken(pid)
	}
	if runtime.GOOS == "linux" {
		if token := procStatStartToken(pid); token != "" {
			return "procstat:" + token
		}
		return ""
	}
	if token := kernelProcessStartToken(pid); token != "" {
		return token
	}
	if token := procStatStartToken(pid); token != "" {
		return "procstat:" + token
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	start := strings.TrimSpace(string(out))
	if start == "" {
		return ""
	}
	return "pslstart:" + start
}

func procStatStartToken(pid int) string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return ""
	}
	stat := string(data)
	end := strings.LastIndex(stat, ") ")
	if end < 0 {
		return ""
	}
	fields := strings.Fields(stat[end+2:])
	if len(fields) <= 19 || fields[0] == "Z" || fields[0] == "X" {
		return ""
	}
	return fields[19]
}

// IsAncestorPID reports whether ancestor is a parent process of pid within a
// bounded depth (e.g., an npm/node wrapper spawning a native harness binary).
func IsAncestorPID(ancestor, pid int) bool {
	if ancestor <= 1 || pid <= 1 || ancestor == pid {
		return false
	}
	cur := pid
	for range 6 {
		ppid := parentPID(cur)
		if ppid <= 1 || ppid == cur {
			return false
		}
		if ppid == ancestor {
			return true
		}
		cur = ppid
	}
	return false
}

func parentPID(pid int) int {
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")); err == nil {
			stat := string(data)
			if end := strings.LastIndex(stat, ") "); end >= 0 {
				fields := strings.Fields(stat[end+2:])
				if len(fields) > 1 {
					if ppid, err := strconv.Atoi(fields[1]); err == nil {
						return ppid
					}
				}
			}
		}
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0
	}
	ppid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return ppid
}
