//go:build unix && !darwin

package live

import (
	"context"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

func kernelProcessStartToken(pid int) string { return "" }

func parentPID(pid int) int {
	if runtime.GOOS == "linux" {
		if fields := procStatFields(pid); len(fields) > 1 {
			if ppid, err := strconv.Atoi(fields[1]); err == nil {
				return ppid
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
