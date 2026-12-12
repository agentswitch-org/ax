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
